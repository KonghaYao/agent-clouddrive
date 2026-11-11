package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/application"
	"github.com/agentclouddrive/agent-clouddrive/internal/bff"
	"github.com/agentclouddrive/agent-clouddrive/internal/config"
	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/route"
)

type bffTestProvider struct {
	authURL      string
	state        string
	nonce        string
	subject      ports.Subject
	revoked      []string
	refresh      ports.TokenSet
	exchange     ports.TokenSet
	refreshed    []string
	refreshCalls int

	endSessionURL   string
	endSessionErr   error
	endSessionCalls int
	endSessionHint  string
	endSessionState string
}

func (p *bffTestProvider) AuthorizationURL(_ context.Context, state, nonce, _ string, _ string) (string, error) {
	p.state, p.nonce = state, nonce
	return p.authURL + "?state=" + url.QueryEscape(state), nil
}
func (p *bffTestProvider) Exchange(context.Context, string, string, string) (ports.TokenSet, error) {
	if p.exchange.AccessToken != "" {
		return p.exchange, nil
	}
	return ports.TokenSet{
		AccessToken: "access-secret", RefreshToken: "refresh-secret", IDToken: "id-token",
		TokenType: "Bearer", ExpiresAt: time.Now().Add(5 * time.Minute),
	}, nil
}
func (p *bffTestProvider) ValidateIDToken(_ context.Context, _ string, nonce string) (ports.Subject, error) {
	if nonce != p.nonce {
		return ports.Subject{}, ports.ErrUnauthorized
	}
	return p.subject, nil
}
func (p *bffTestProvider) Refresh(_ context.Context, token, organizationID string) (ports.TokenSet, error) {
	p.refreshCalls++
	p.refreshed = append(p.refreshed, token)
	return p.refresh, nil
}
func (p *bffTestProvider) Revoke(_ context.Context, token string) error {
	p.revoked = append(p.revoked, token)
	return nil
}
func (p *bffTestProvider) EndSessionURL(_ context.Context, idTokenHint, postLogoutRedirectURI, state string) (string, error) {
	p.endSessionCalls++
	p.endSessionHint, p.endSessionState = idTokenHint, state
	return p.endSessionURL, p.endSessionErr
}

type bffTestStore struct {
	mu       sync.Mutex
	sessions map[string]bff.Session
}

func newBFFTestStore() *bffTestStore { return &bffTestStore{sessions: map[string]bff.Session{}} }
func (s *bffTestStore) Create(_ context.Context, session bff.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[string(session.Hash)] = session
	return nil
}
func (s *bffTestStore) Get(_ context.Context, hash []byte) (bff.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[string(hash)]
	if !ok {
		return bff.Session{}, ports.ErrNotFound
	}
	return session, nil
}
func (s *bffTestStore) Delete(_ context.Context, hash []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, string(hash))
	return nil
}
func (s *bffTestStore) UpdateLocked(_ context.Context, hash []byte, fn func(bff.Session) (bff.Session, error)) (bff.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[string(hash)]
	if !ok {
		return bff.Session{}, ports.ErrNotFound
	}
	updated, e := fn(session)
	if e != nil {
		return bff.Session{}, e
	}
	s.sessions[string(hash)] = updated
	return updated, nil
}

func bffTestAPI(t *testing.T, store *bffTestStore, provider *bffTestProvider, upstreams ...string) *API {
	t.Helper()
	upstream := ""
	if len(upstreams) > 0 {
		upstream = upstreams[0]
	}
	provider.authURL = "https://idp.test/auth"
	provider.subject = ports.Subject{Issuer: "https://idp.test/oidc", Subject: "user-1"}
	if provider.endSessionURL == "" && provider.endSessionErr == nil {
		provider.endSessionURL = "https://idp.test/oidc/session/end?client_id=web-app"
	}
	if provider.refresh.AccessToken == "" {
		provider.refresh = ports.TokenSet{AccessToken: "refreshed", TokenType: "Bearer", ExpiresAt: time.Now().Add(10 * time.Minute)}
	}
	service, e := bff.New(bff.Config{
		Issuer: "https://idp.test/oidc", ClientID: "web-app", ClientSecret: "secret",
		RedirectURI: "https://drive.test/drive/auth/callback", Audience: "https://drive.test/v2",
		PublicURL: "https://drive.test", PostLogoutRedirectURI: "https://drive.test/drive/",
		Scopes: []string{"openid", "profile", "offline_access"}, SessionTTL: 8 * time.Hour,
		TransactionTTL: 10 * time.Minute, SessionKey: []byte(strings.Repeat("k", 32)),
	}, provider, store)
	if e != nil {
		t.Fatal(e)
	}
	return &API{
		Service: &application.Service{Config: config.Config{AllowedOrigins: []string{"https://drive.test"}, BFFAPIUpstream: upstream}},
		BFF:     service,
	}
}

func responseCookies(t *testing.T, result *protocol.Response) map[string]string {
	t.Helper()
	out := map[string]string{}
	result.Header.VisitAllCookie(func(key, value []byte) {
		out[string(key)] = string(value)
	})
	return out
}

func cookieValue(raw string) string {
	first := strings.SplitN(raw, ";", 2)[0]
	parts := strings.SplitN(first, "=", 2)
	if len(parts) != 2 {
		return ""
	}
	return parts[1]
}

func TestBFFLoginCallbackSessionAndLogoutHTTP(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	api := bffTestAPI(t, store, provider)
	engine := api.Server().Engine

	login := ut.PerformRequest(engine, "GET", "/drive/auth/login", nil)
	if login.Code != 302 {
		t.Fatalf("login status=%d body=%s", login.Code, login.Body.String())
	}
	if location := login.Result().Header.Get("Location"); !strings.HasPrefix(location, provider.authURL) {
		t.Fatalf("login location=%q", location)
	}
	txCookies := responseCookies(t, login.Result())
	txRaw, ok := txCookies[bff.TransactionCookieName]
	if !ok {
		t.Fatal("transaction cookie missing")
	}
	txLower := strings.ToLower(txRaw)
	if !strings.Contains(txLower, "path="+bff.TransactionCookiePath) || !strings.Contains(txLower, "httponly") ||
		!strings.Contains(txLower, "secure") || !strings.Contains(txLower, "samesite=lax") {
		t.Fatalf("transaction cookie flags wrong: %s", txRaw)
	}

	callbackPath := "/drive/auth/callback?state=" + url.QueryEscape(provider.state) + "&code=code-1"
	callback := ut.PerformRequest(engine, "GET", callbackPath, nil, ut.Header{Key: "Cookie", Value: bff.TransactionCookieName + "=" + cookieValue(txRaw)})
	if callback.Code != 302 {
		t.Fatalf("callback status=%d body=%s", callback.Code, callback.Body.String())
	}
	cookies := responseCookies(t, callback.Result())
	sessionRaw, ok := cookies[bff.SessionCookieName]
	if !ok {
		t.Fatal("session cookie missing")
	}
	csrfRaw, ok := cookies[bff.CSRFCookieName]
	if !ok {
		t.Fatal("csrf cookie missing")
	}
	sessionLower := strings.ToLower(sessionRaw)
	if !strings.Contains(sessionLower, "path="+bff.SessionCookiePath) || !strings.Contains(sessionLower, "httponly") ||
		!strings.Contains(sessionLower, "secure") || !strings.Contains(sessionLower, "samesite=lax") {
		t.Fatalf("session cookie flags wrong: %s", sessionRaw)
	}
	csrfLower := strings.ToLower(csrfRaw)
	if strings.Contains(csrfLower, "httponly") || !strings.Contains(csrfLower, "path="+bff.SessionCookiePath) {
		t.Fatalf("csrf cookie flags wrong: %s", csrfRaw)
	}
	if strings.Contains(callback.Body.String(), "access-secret") || strings.Contains(callback.Body.String(), "refresh-secret") {
		t.Fatal("callback body leaked tokens")
	}
	if cleared, ok := cookies[bff.TransactionCookieName]; !ok || !strings.Contains(strings.ToLower(cleared), "max-age=0") {
		t.Fatalf("callback did not clear transaction cookie: %q", cleared)
	}

	sessionCookie := bff.SessionCookieName + "=" + cookieValue(sessionRaw)
	csrf := cookieValue(csrfRaw)
	session := ut.PerformRequest(engine, "GET", "/drive/bff/session", nil, ut.Header{Key: "Cookie", Value: sessionCookie})
	if session.Code != 200 {
		t.Fatalf("session status=%d body=%s", session.Code, session.Body.String())
	}
	var body map[string]any
	if e := json.Unmarshal(session.Body.Bytes(), &body); e != nil || body["subject"] != "user-1" {
		t.Fatalf("session body=%s err=%v", session.Body.String(), e)
	}
	if strings.Contains(session.Body.String(), "access-secret") || strings.Contains(session.Body.String(), "refresh-secret") {
		t.Fatal("session endpoint leaked tokens")
	}

	logout := ut.PerformRequest(engine, "POST", "/drive/auth/logout", nil,
		ut.Header{Key: "Cookie", Value: sessionCookie}, ut.Header{Key: "X-CSRF-Token", Value: csrf})
	if logout.Code != 200 {
		t.Fatalf("logout status=%d body=%s", logout.Code, logout.Body.String())
	}
	var logoutBody map[string]any
	if e := json.Unmarshal(logout.Body.Bytes(), &logoutBody); e != nil {
		t.Fatalf("logout body=%s err=%v", logout.Body.String(), e)
	}
	if logoutBody["logged_out"] != true || logoutBody["sso_logout"] != true ||
		logoutBody["logout_url"] != provider.endSessionURL || logoutBody["state"] != provider.endSessionState || provider.endSessionState == "" {
		t.Fatalf("logout body wrong: %s", logout.Body.String())
	}
	if provider.endSessionHint != "id-token" {
		t.Fatalf("logout did not offer the stored ID token as hint: %q", provider.endSessionHint)
	}
	if len(store.sessions) != 0 || len(provider.revoked) != 1 || provider.revoked[0] != "refresh-secret" {
		t.Fatalf("logout did not revoke/delete: sessions=%d revoked=%#v", len(store.sessions), provider.revoked)
	}
	logoutCookies := responseCookies(t, logout.Result())
	if len(logoutCookies) != 0 {
		// A logout response may arrive after the user has already started a new
		// login. Any Set-Cookie here (especially drive_bff_tx) could clear the
		// fresh transaction and break its callback.
		t.Fatalf("logout must not mutate cookies, got %#v", logoutCookies)
	}
	after := ut.PerformRequest(engine, "GET", "/drive/bff/session", nil, ut.Header{Key: "Cookie", Value: sessionCookie})
	if after.Code != 401 {
		t.Fatalf("session remained after logout: %d", after.Code)
	}
	// Session and CSRF cookies are written only by a successful callback. A
	// late 401 must not clear a session created by another tab.
	if afterCookies := responseCookies(t, after.Result()); len(afterCookies) != 0 {
		t.Fatalf("session 401 must not mutate cookies: %#v", afterCookies)
	}
}

func TestBFFLogoutDegradesWithoutEndSessionEndpoint(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{endSessionErr: ports.ErrUnavailable}
	api := bffTestAPI(t, store, provider)
	engine := api.Server().Engine
	session, csrf := bffLoginCookies(t, engine, provider)
	logout := ut.PerformRequest(engine, "POST", "/drive/auth/logout", nil,
		ut.Header{Key: "Cookie", Value: session}, ut.Header{Key: "X-CSRF-Token", Value: csrf})
	if logout.Code != 200 {
		t.Fatalf("logout status=%d body=%s", logout.Code, logout.Body.String())
	}
	var body map[string]any
	if e := json.Unmarshal(logout.Body.Bytes(), &body); e != nil {
		t.Fatal(e)
	}
	if body["logged_out"] != true || body["sso_logout"] != false || body["logout_url"] != "" {
		t.Fatalf("degraded logout body wrong: %s", logout.Body.String())
	}
	if len(store.sessions) != 0 {
		t.Fatal("degraded logout did not delete the local session")
	}
	if cookies := responseCookies(t, logout.Result()); len(cookies) != 0 {
		t.Fatalf("degraded logout mutated cookies: %#v", cookies)
	}
}

func TestBFFLogoutRejectsCSRFWithoutSideEffects(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	api := bffTestAPI(t, store, provider)
	engine := api.Server().Engine
	session, _ := bffLoginCookies(t, engine, provider)
	logout := ut.PerformRequest(engine, "POST", "/drive/auth/logout", nil,
		ut.Header{Key: "Cookie", Value: session}, ut.Header{Key: "X-CSRF-Token", Value: "wrong"})
	if logout.Code != 403 {
		t.Fatalf("wrong CSRF status=%d body=%s", logout.Code, logout.Body.String())
	}
	if len(store.sessions) != 1 || provider.endSessionCalls != 0 || len(provider.revoked) != 0 {
		t.Fatalf("rejected logout had side effects: sessions=%d sso=%d revoked=%#v", len(store.sessions), provider.endSessionCalls, provider.revoked)
	}
	if cookies := responseCookies(t, logout.Result()); len(cookies) != 0 {
		t.Fatalf("rejected logout mutated cookies: %#v", cookies)
	}
}

func TestBFFReloginAfterLogout(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	api := bffTestAPI(t, store, provider)
	engine := api.Server().Engine
	session, csrf := bffLoginCookies(t, engine, provider)

	logout := ut.PerformRequest(engine, "POST", "/drive/auth/logout", nil,
		ut.Header{Key: "Cookie", Value: session}, ut.Header{Key: "X-CSRF-Token", Value: csrf})
	if logout.Code != 200 {
		t.Fatalf("logout status=%d body=%s", logout.Code, logout.Body.String())
	}
	if cookies := responseCookies(t, logout.Result()); len(cookies) != 0 {
		t.Fatalf("logout response would race a fresh login: %#v", cookies)
	}

	// The user can immediately start a new login after logout. Its transaction
	// cookie must survive, and the callback must establish a new session.
	freshSession, _ := bffLoginCookies(t, engine, provider)
	result := ut.PerformRequest(engine, "GET", "/drive/bff/session", nil, ut.Header{Key: "Cookie", Value: freshSession})
	if result.Code != 200 {
		t.Fatalf("session after relogin status=%d body=%s", result.Code, result.Body.String())
	}
}

func TestBFFCallbackRejectsBadStateAndMissingCSRF(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	api := bffTestAPI(t, store, provider)
	engine := api.Server().Engine
	login := ut.PerformRequest(engine, "GET", "/drive/auth/login", nil)
	txRaw := responseCookies(t, login.Result())[bff.TransactionCookieName]

	bad := ut.PerformRequest(engine, "GET", "/drive/auth/callback?state=wrong&code=code", nil,
		ut.Header{Key: "Cookie", Value: bff.TransactionCookieName + "=" + cookieValue(txRaw)})
	if bad.Code != 400 {
		t.Fatalf("bad state status=%d", bad.Code)
	}
	if len(store.sessions) != 0 {
		t.Fatal("bad state created a session")
	}

	callbackPath := "/drive/auth/callback?state=" + url.QueryEscape(provider.state) + "&code=code"
	callback := ut.PerformRequest(engine, "GET", callbackPath, nil,
		ut.Header{Key: "Cookie", Value: bff.TransactionCookieName + "=" + cookieValue(txRaw)})
	if callback.Code != 302 {
		t.Fatalf("callback status=%d", callback.Code)
	}
	cookies := responseCookies(t, callback.Result())
	sessionCookie := bff.SessionCookieName + "=" + cookieValue(cookies[bff.SessionCookieName])
	logout := ut.PerformRequest(engine, "POST", "/drive/auth/logout", nil, ut.Header{Key: "Cookie", Value: sessionCookie})
	if logout.Code != 401 {
		t.Fatalf("logout without CSRF status=%d", logout.Code)
	}
	if len(store.sessions) != 1 {
		t.Fatal("logout without CSRF deleted the session")
	}
}

func TestBFFExpiredSessionRejectedAndOriginAllowsPublicURL(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	api := bffTestAPI(t, store, provider)
	raw := "expired-session"
	hash := sha256.Sum256([]byte(raw))
	store.sessions[string(hash[:])] = bff.Session{
		Hash: hash[:], Issuer: "https://idp.test/oidc", Subject: "user-1",
		ExpiresAt: time.Now().Add(-time.Minute), AccessExpiresAt: time.Now().Add(-time.Minute),
	}
	result := ut.PerformRequest(api.Server().Engine, "GET", "/drive/bff/session", nil,
		ut.Header{Key: "Cookie", Value: bff.SessionCookieName + "=" + raw})
	if result.Code != 401 {
		t.Fatalf("expired session status=%d", result.Code)
	}
	if len(store.sessions) != 0 {
		t.Fatal("expired session was not removed")
	}
	if !api.origin("https://drive.test") || api.origin("https://drive.test.evil") {
		t.Fatal("BFF public origin was not accepted exactly")
	}
}

func TestBFFRoutesAbsentWhenDisabled(t *testing.T) {
	api := &API{Service: &application.Service{Config: config.Config{AllowedOrigins: []string{"https://drive.test"}}}}
	for _, path := range []string{"/drive/auth/login", "/drive/auth/callback", "/drive/bff/session", "/drive/bff/v1/files"} {
		result := ut.PerformRequest(api.Server().Engine, "GET", path, nil)
		if result.Code != 404 {
			t.Fatalf("%s registered while BFF disabled: %d", path, result.Code)
		}
	}
	result := ut.PerformRequest(api.Server().Engine, "POST", "/drive/auth/logout", nil)
	if result.Code != 404 {
		t.Fatalf("logout registered while BFF disabled: %d", result.Code)
	}
}

type proxyCapture struct {
	mu          sync.Mutex
	calls       int
	method      string
	path        string
	query       string
	body        string
	auth        string
	cookie      string
	csrf        string
	contentType string
}

func (p *proxyCapture) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	p.mu.Lock()
	p.calls++
	p.method = r.Method
	p.path = r.URL.Path
	p.query = r.URL.RawQuery
	p.body = string(body)
	p.auth = r.Header.Get("Authorization")
	p.cookie = r.Header.Get("Cookie")
	p.csrf = r.Header.Get("X-CSRF-Token")
	p.contentType = r.Header.Get("Content-Type")
	p.mu.Unlock()
	switch r.URL.Path {
	case "/v2/fail":
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream secret body"))
	case "/v2/redirect":
		w.Header().Set("Location", "https://evil.example")
		w.WriteHeader(http.StatusFound)
	case "/v2/unauthorized":
		w.WriteHeader(http.StatusUnauthorized)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "upstream=should-not-pass")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
}

type proxySnapshot struct {
	calls       int
	method      string
	path        string
	query       string
	body        string
	auth        string
	cookie      string
	csrf        string
	contentType string
}

func (p *proxyCapture) snapshot() proxySnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return proxySnapshot{calls: p.calls, method: p.method, path: p.path, query: p.query, body: p.body, auth: p.auth, cookie: p.cookie, csrf: p.csrf, contentType: p.contentType}
}

func bffLoginCookies(t *testing.T, engine *route.Engine, provider *bffTestProvider) (string, string) {
	t.Helper()
	login := ut.PerformRequest(engine, "GET", "/drive/auth/login", nil)
	txRaw := responseCookies(t, login.Result())[bff.TransactionCookieName]
	if txRaw == "" {
		t.Fatal("login did not set transaction cookie")
	}
	callback := ut.PerformRequest(engine, "GET", "/drive/auth/callback?state="+url.QueryEscape(provider.state)+"&code=code", nil,
		ut.Header{Key: "Cookie", Value: bff.TransactionCookieName + "=" + cookieValue(txRaw)})
	cookies := responseCookies(t, callback.Result())
	session := bff.SessionCookieName + "=" + cookieValue(cookies[bff.SessionCookieName])
	csrf := cookieValue(cookies[bff.CSRFCookieName])
	if session == bff.SessionCookieName+"=" || csrf == "" {
		t.Fatalf("callback did not create session: %s", callback.Body.String())
	}
	return session, csrf
}

func TestBFFProxyForwardsRequestAndInjectsToken(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	capture := &proxyCapture{}
	upstream := httptest.NewServer(http.HandlerFunc(capture.serve))
	defer upstream.Close()
	api := bffTestAPI(t, store, provider, upstream.URL)
	engine := api.Server().Engine
	session, csrf := bffLoginCookies(t, engine, provider)

	result := ut.PerformRequest(engine, "GET", "/drive/bff/v1/echo?limit=2&x=a", nil,
		ut.Header{Key: "Cookie", Value: "other=1; " + session},
		ut.Header{Key: "Authorization", Value: "Bearer attacker"},
		ut.Header{Key: "X-CSRF-Token", Value: csrf})
	if result.Code != 200 || result.Body.String() != `{"ok":true}` {
		t.Fatalf("proxy response status=%d body=%s", result.Code, result.Body.String())
	}
	if strings.Contains(string(result.Result().Header.Peek("Set-Cookie")), "upstream=") {
		t.Fatal("upstream Set-Cookie was forwarded")
	}
	got := capture.snapshot()
	if got.calls != 1 || got.method != "GET" || got.path != "/v2/echo" || got.query != "limit=2&x=a" ||
		got.auth != "Bearer access-secret" || got.cookie != "" || got.csrf != "" {
		t.Fatalf("upstream request wrong: %+v", got)
	}
}

func TestBFFProxyCSRFAndBodyAndClientHeaders(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	capture := &proxyCapture{}
	upstream := httptest.NewServer(http.HandlerFunc(capture.serve))
	defer upstream.Close()
	api := bffTestAPI(t, store, provider, upstream.URL)
	engine := api.Server().Engine
	session, csrf := bffLoginCookies(t, engine, provider)

	body := `{"name":"x"}`
	ok := ut.PerformRequest(engine, "POST", "/drive/bff/v1/echo?x=1", &ut.Body{Body: bytes.NewBufferString(body), Len: len(body)},
		ut.Header{Key: "Cookie", Value: session},
		ut.Header{Key: "X-CSRF-Token", Value: csrf},
		ut.Header{Key: "Content-Type", Value: "application/json"},
		ut.Header{Key: "Authorization", Value: "Bearer attacker"})
	if ok.Code != 200 {
		t.Fatalf("POST status=%d body=%s", ok.Code, ok.Body.String())
	}
	got := capture.snapshot()
	if got.method != "POST" || got.body != body || got.contentType != "application/json" || got.auth != "Bearer access-secret" {
		t.Fatalf("POST forwarding wrong: %+v", got)
	}

	missing := ut.PerformRequest(engine, "POST", "/drive/bff/v1/echo", &ut.Body{Body: bytes.NewBufferString(body), Len: len(body)},
		ut.Header{Key: "Cookie", Value: session})
	if missing.Code != 403 {
		t.Fatalf("missing CSRF status=%d", missing.Code)
	}
	wrong := ut.PerformRequest(engine, "POST", "/drive/bff/v1/echo", &ut.Body{Body: bytes.NewBufferString(body), Len: len(body)},
		ut.Header{Key: "Cookie", Value: session}, ut.Header{Key: "X-CSRF-Token", Value: "wrong"})
	if wrong.Code != 403 {
		t.Fatalf("wrong CSRF status=%d", wrong.Code)
	}
	if calls := capture.snapshot().calls; calls != 1 {
		t.Fatalf("rejected CSRF reached upstream: %d calls", calls)
	}
}

func TestBFFProxyMissingExpiredSessionAndUpstreamFailures(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	capture := &proxyCapture{}
	upstream := httptest.NewServer(http.HandlerFunc(capture.serve))
	defer upstream.Close()
	api := bffTestAPI(t, store, provider, upstream.URL)
	engine := api.Server().Engine

	missing := ut.PerformRequest(engine, "GET", "/drive/bff/v1/echo", nil)
	if missing.Code != 401 {
		t.Fatalf("missing session status=%d", missing.Code)
	}
	if cookies := responseCookies(t, missing.Result()); len(cookies) != 0 {
		t.Fatalf("proxy 401 must not mutate cookies: %#v", cookies)
	}
	rawExpired := "expired-session"
	hash := sha256.Sum256([]byte(rawExpired))
	store.sessions[string(hash[:])] = bff.Session{
		Hash: hash[:], Issuer: "https://idp.test/oidc", Subject: "user-1",
		AccessTokenEnc: []byte("ciphertext"), CSRFHash: bytes.Repeat([]byte{1}, 32),
		ExpiresAt: time.Now().Add(-time.Minute), AccessExpiresAt: time.Now().Add(-time.Minute),
	}
	expired := ut.PerformRequest(engine, "GET", "/drive/bff/v1/echo", nil, ut.Header{Key: "Cookie", Value: bff.SessionCookieName + "=" + rawExpired})
	if expired.Code != 401 {
		t.Fatalf("expired session status=%d", expired.Code)
	}
	if cookies := responseCookies(t, expired.Result()); len(cookies) != 0 {
		t.Fatalf("expired-session 401 must not mutate cookies: %#v", cookies)
	}

	session, _ := bffLoginCookies(t, engine, provider)
	failed := ut.PerformRequest(engine, "GET", "/drive/bff/v1/fail", nil, ut.Header{Key: "Cookie", Value: session})
	if failed.Code != 502 || strings.Contains(failed.Body.String(), "upstream secret body") {
		t.Fatalf("upstream 5xx handling status=%d body=%s", failed.Code, failed.Body.String())
	}
	if len(store.sessions) != 1 {
		t.Fatal("upstream 5xx deleted the session")
	}
	redirect := ut.PerformRequest(engine, "GET", "/drive/bff/v1/redirect", nil, ut.Header{Key: "Cookie", Value: session})
	if redirect.Code != 302 || capture.snapshot().calls != 2 {
		t.Fatalf("redirect was followed or not passed: status=%d calls=%d", redirect.Code, capture.snapshot().calls)
	}
	unauthorized := ut.PerformRequest(engine, "GET", "/drive/bff/v1/unauthorized", nil, ut.Header{Key: "Cookie", Value: session})
	if unauthorized.Code != 401 || len(store.sessions) != 0 {
		t.Fatalf("upstream 401 did not invalidate session: status=%d sessions=%d", unauthorized.Code, len(store.sessions))
	}
	if cookies := responseCookies(t, unauthorized.Result()); len(cookies) != 0 {
		t.Fatalf("upstream 401 must not mutate cookies: %#v", cookies)
	}
}

func TestBFFProxyRefreshesAndRotatesToken(t *testing.T) {
	store, provider := newBFFTestStore(), &bffTestProvider{}
	provider.exchange = ports.TokenSet{
		AccessToken: "access-old", RefreshToken: "refresh-old", IDToken: "id-token",
		TokenType: "Bearer", ExpiresAt: time.Now().Add(5 * time.Second),
	}
	provider.refresh = ports.TokenSet{
		AccessToken: "access-new", RefreshToken: "refresh-new", TokenType: "Bearer",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	capture := &proxyCapture{}
	upstream := httptest.NewServer(http.HandlerFunc(capture.serve))
	defer upstream.Close()
	api := bffTestAPI(t, store, provider, upstream.URL)
	engine := api.Server().Engine
	session, _ := bffLoginCookies(t, engine, provider)

	result := ut.PerformRequest(engine, "GET", "/drive/bff/v1/echo", nil, ut.Header{Key: "Cookie", Value: session})
	if result.Code != 200 {
		t.Fatalf("proxy status=%d body=%s", result.Code, result.Body.String())
	}
	if got := capture.snapshot().auth; got != "Bearer access-new" {
		t.Fatalf("refreshed token not injected: %q", got)
	}
	if provider.refreshCalls != 1 || len(provider.refreshed) != 1 || provider.refreshed[0] != "refresh-old" {
		t.Fatalf("refresh rotation wrong: calls=%d values=%#v", provider.refreshCalls, provider.refreshed)
	}
	hash := sha256.Sum256([]byte(strings.TrimPrefix(session, bff.SessionCookieName+"=")))
	stored := store.sessions[string(hash[:])]
	if strings.Contains(string(stored.AccessTokenEnc), "access-new") || strings.Contains(string(stored.RefreshTokenEnc), "refresh-new") {
		t.Fatal("rotated tokens stored in plaintext")
	}
}
