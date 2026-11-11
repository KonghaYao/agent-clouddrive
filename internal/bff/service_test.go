package bff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

type fakeProvider struct {
	authURL       string
	authErr       error
	tokens        ports.TokenSet
	exchangeErr   error
	subject       ports.Subject
	idErr         error
	revokeErr     error
	revoked       []string
	state         string
	nonce         string
	challenge     string
	redirect      string
	code          string
	verifier      string
	exchangeCalls int
	idNonce       string
	refreshTokens ports.TokenSet
	refreshErr    error
	refreshCalls  int
	refreshed     []string
	refreshedOrgs []string
	refreshDelay  time.Duration

	endSessionURL      string
	endSessionErr      error
	endSessionCalls    int
	endSessionHint     string
	endSessionRedirect string
	endSessionState    string
}

func (f *fakeProvider) AuthorizationURL(_ context.Context, state, nonce, challenge, redirect string) (string, error) {
	f.state, f.nonce, f.challenge, f.redirect = state, nonce, challenge, redirect
	return f.authURL, f.authErr
}
func (f *fakeProvider) Exchange(_ context.Context, code, verifier, redirect string) (ports.TokenSet, error) {
	f.exchangeCalls++
	f.code, f.verifier, f.redirect = code, verifier, redirect
	return f.tokens, f.exchangeErr
}
func (f *fakeProvider) ValidateIDToken(_ context.Context, _ string, nonce string) (ports.Subject, error) {
	f.idNonce = nonce
	return f.subject, f.idErr
}
func (f *fakeProvider) Refresh(_ context.Context, token, organizationID string) (ports.TokenSet, error) {
	f.refreshCalls++
	f.refreshed = append(f.refreshed, token)
	f.refreshedOrgs = append(f.refreshedOrgs, organizationID)
	if f.refreshDelay > 0 {
		time.Sleep(f.refreshDelay)
	}
	return f.refreshTokens, f.refreshErr
}
func (f *fakeProvider) Revoke(_ context.Context, token string) error {
	f.revoked = append(f.revoked, token)
	return f.revokeErr
}
func (f *fakeProvider) EndSessionURL(_ context.Context, idTokenHint, postLogoutRedirectURI, state string) (string, error) {
	f.endSessionCalls++
	f.endSessionHint, f.endSessionRedirect, f.endSessionState = idTokenHint, postLogoutRedirectURI, state
	return f.endSessionURL, f.endSessionErr
}

type memStore struct {
	mu         sync.Mutex
	sessions   map[string]Session
	orgs       map[string]string
	failCreate bool
	failDelete bool
	deletes    int
}

func (m *memStore) EnsurePersonalOrganization(_ context.Context, issuer, subject string, ensure func(context.Context) (string, error)) (string, error) {
	m.mu.Lock()
	if organizationID, ok := m.orgs[issuer+"\x00"+subject]; ok {
		m.mu.Unlock()
		return organizationID, nil
	}
	m.mu.Unlock()
	organizationID, e := ensure(context.Background())
	if e != nil {
		return "", e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.orgs == nil {
		m.orgs = map[string]string{}
	}
	m.orgs[issuer+"\x00"+subject] = organizationID
	return organizationID, nil
}

type fakeProvisioner struct {
	name, description, userID, roleName string
	organizationID                      string
	calls                               int
}

func (p *fakeProvisioner) EnsureOrganization(_ context.Context, name, description, userID, roleName string) (string, error) {
	p.calls++
	p.name, p.description, p.userID, p.roleName = name, description, userID, roleName
	if p.organizationID == "" {
		return "org-1", nil
	}
	return p.organizationID, nil
}

func newMemStore() *memStore {
	return &memStore{sessions: map[string]Session{}, orgs: map[string]string{}}
}
func (m *memStore) Create(_ context.Context, session Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failCreate {
		return errors.New("db down")
	}
	copySession := session
	copySession.Hash = append([]byte{}, session.Hash...)
	copySession.AccessTokenEnc = append([]byte{}, session.AccessTokenEnc...)
	copySession.RefreshTokenEnc = append([]byte{}, session.RefreshTokenEnc...)
	copySession.CSRFHash = append([]byte{}, session.CSRFHash...)
	m.sessions[string(session.Hash)] = copySession
	return nil
}
func (m *memStore) Get(_ context.Context, hash []byte) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[string(hash)]
	if !ok {
		return Session{}, ports.ErrNotFound
	}
	return session, nil
}
func (m *memStore) Delete(_ context.Context, hash []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failDelete {
		return errors.New("db down")
	}
	delete(m.sessions, string(hash))
	m.deletes++
	return nil
}

func (m *memStore) UpdateLocked(_ context.Context, hash []byte, fn func(Session) (Session, error)) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[string(hash)]
	if !ok {
		return Session{}, ports.ErrNotFound
	}
	updated, e := fn(session)
	if e != nil {
		return Session{}, e
	}
	m.sessions[string(hash)] = updated
	return updated, nil
}

func testConfig() Config {
	return Config{
		Issuer:                "https://idp.test/oidc",
		ClientID:              "web-app",
		ClientSecret:          "client-secret",
		RedirectURI:           "https://drive.test/drive/auth/callback",
		Audience:              "https://drive.test/v2",
		PublicURL:             "https://drive.test",
		PostLogoutRedirectURI: "https://drive.test/drive/",
		Scopes:                []string{"openid", "profile", "email", "offline_access"},
		SessionTTL:            8 * time.Hour,
		TransactionTTL:        10 * time.Minute,
		SessionKey:            []byte(strings.Repeat("k", 32)),
	}
}

func newFixture(t *testing.T) (*Service, *fakeProvider, *memStore, time.Time) {
	t.Helper()
	now := time.Unix(1800000000, 0)
	provider := &fakeProvider{
		authURL:       "https://idp.test/oidc/auth",
		endSessionURL: "https://idp.test/oidc/session/end",
		tokens: ports.TokenSet{
			AccessToken:  "access-secret",
			RefreshToken: "refresh-secret",
			IDToken:      "id-token",
			TokenType:    "Bearer",
			ExpiresAt:    now.Add(5 * time.Minute),
		},
		subject: ports.Subject{Issuer: "https://idp.test/oidc", Subject: "user-1", ExpiresAt: now.Add(5 * time.Minute)},
		refreshTokens: ports.TokenSet{
			AccessToken: "refreshed-access", RefreshToken: "rotated-refresh", IDToken: "new-id-token",
			TokenType: "Bearer", ExpiresAt: now.Add(10 * time.Minute),
		},
	}
	store := newMemStore()
	service, e := New(testConfig(), provider, store)
	if e != nil {
		t.Fatal(e)
	}
	service.now = func() time.Time { return now }
	return service, provider, store, now
}

func beginLogin(t *testing.T, service *Service, provider *fakeProvider) (LoginTransaction, transaction) {
	t.Helper()
	login, e := service.BeginLogin(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	tx, e := service.openTransaction(login.Cookie)
	if e != nil {
		t.Fatal(e)
	}
	return login, tx
}

func TestLoginTransactionEncryptsStateNonceAndPKCE(t *testing.T) {
	service, provider, _, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	if provider.state != tx.State || provider.nonce != tx.Nonce || provider.redirect != service.cfg.RedirectURI {
		t.Fatalf("provider transaction mismatch: %+v %+v", provider, tx)
	}
	expectedChallenge := pkceChallenge(tx.Verifier)
	if provider.challenge != expectedChallenge || len(expectedChallenge) < 40 {
		t.Fatalf("PKCE challenge mismatch: %q", provider.challenge)
	}
	if strings.Contains(login.Cookie, tx.State) || strings.Contains(login.Cookie, tx.Nonce) || strings.Contains(login.Cookie, tx.Verifier) {
		t.Fatal("transaction cookie leaked plaintext state/nonce/verifier")
	}
	if login.URL != provider.authURL || login.MaxAge != 600 || !service.CookieSecure() {
		t.Fatalf("login result wrong: %+v", login)
	}
}

func TestCallbackValidatesStateNonceAndStoresOnlyEncryptedTokens(t *testing.T) {
	service, provider, store, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	result, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code-1")
	if e != nil {
		t.Fatal(e)
	}
	if provider.code != "code-1" || provider.verifier != tx.Verifier || provider.redirect != service.cfg.RedirectURI || provider.idNonce != tx.Nonce {
		t.Fatalf("callback provider calls wrong: %+v", provider)
	}
	if result.SessionID == "" || result.CSRF == "" || result.Subject.Subject != "user-1" {
		t.Fatalf("login result missing: %+v", result)
	}
	hash := sha256.Sum256([]byte(result.SessionID))
	session, e := store.Get(context.Background(), hash[:])
	if e != nil {
		t.Fatal(e)
	}
	if string(session.Hash) == result.SessionID || session.Subject != "user-1" || len(session.AccessTokenEnc) == 0 || len(session.RefreshTokenEnc) == 0 {
		t.Fatalf("session persistence wrong: %+v", session)
	}
	if strings.Contains(string(session.AccessTokenEnc), "access-secret") || strings.Contains(string(session.RefreshTokenEnc), "refresh-secret") {
		t.Fatal("tokens stored in plaintext")
	}
	if string(session.CSRFHash) == result.CSRF {
		t.Fatal("CSRF token stored in plaintext")
	}
	info, e := service.Session(context.Background(), result.SessionID)
	if e != nil || info.Subject != "user-1" || info.Issuer != "https://idp.test/oidc" {
		t.Fatalf("session lookup: %+v %v", info, e)
	}
	encoded, _ := json.Marshal(info)
	if strings.Contains(string(encoded), "access-secret") || strings.Contains(string(encoded), "refresh-secret") {
		t.Fatal("session metadata leaked a token")
	}
}

func TestCallbackRejectsBadStateNonceAndTransaction(t *testing.T) {
	service, provider, _, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	if _, e := service.CompleteLogin(context.Background(), login.Cookie, "wrong-state", "code"); !errors.Is(e, ErrInvalidTransaction) {
		t.Fatalf("bad state accepted: %v", e)
	}
	if provider.exchangeCalls != 0 {
		t.Fatal("provider exchange ran for bad state")
	}
	provider.idErr = ports.ErrUnauthorized
	if _, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code"); !errors.Is(e, ErrUnauthenticated) {
		t.Fatalf("bad nonce accepted: %v", e)
	}
	if len(provider.revoked) != 1 || provider.revoked[0] != "refresh-secret" {
		t.Fatalf("tokens issued for an invalid nonce were not revoked: %#v", provider.revoked)
	}
	if _, e := service.CompleteLogin(context.Background(), "tampered", tx.State, "code"); !errors.Is(e, ErrInvalidTransaction) {
		t.Fatalf("tampered transaction accepted: %v", e)
	}
}

func TestTransactionAndSessionExpiry(t *testing.T) {
	service, provider, store, now := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	service.now = func() time.Time { return now.Add(11 * time.Minute) }
	if _, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code"); !errors.Is(e, ErrInvalidTransaction) {
		t.Fatalf("expired transaction accepted: %v", e)
	}

	service.now = func() time.Time { return now }
	login, tx = beginLogin(t, service, provider)
	result, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
	if e != nil {
		t.Fatal(e)
	}
	service.now = func() time.Time { return now.Add(9 * time.Hour) }
	if _, e := service.Session(context.Background(), result.SessionID); !errors.Is(e, ErrUnauthenticated) {
		t.Fatalf("expired session accepted: %v", e)
	}
	if store.deletes == 0 {
		t.Fatal("expired session was not removed on read")
	}
}

func TestLogoutRequiresCSRFAndDeletesSession(t *testing.T) {
	service, provider, store, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	loginResult, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
	if e != nil {
		t.Fatal(e)
	}
	if _, e := service.Logout(context.Background(), loginResult.SessionID, "wrong-csrf"); !errors.Is(e, ErrCSRF) {
		t.Fatalf("wrong CSRF accepted: %v", e)
	}
	if len(store.sessions) != 1 {
		t.Fatal("wrong CSRF deleted the session")
	}
	if provider.endSessionCalls != 0 {
		t.Fatal("wrong CSRF built an end-session URL")
	}
	provider.revokeErr = ports.ErrUnavailable
	result, e := service.Logout(context.Background(), loginResult.SessionID, loginResult.CSRF)
	if e != nil {
		t.Fatalf("best-effort revoke failure blocked logout: %v", e)
	}
	if len(store.sessions) != 0 {
		t.Fatal("logout did not delete the session")
	}
	if len(provider.revoked) != 1 || provider.revoked[0] != "refresh-secret" {
		t.Fatalf("refresh token not revoked: %#v", provider.revoked)
	}
	if !result.SSOLogout || result.URL != provider.endSessionURL || result.State == "" {
		t.Fatalf("logout result missing SSO navigation: %+v", result)
	}
	if provider.endSessionRedirect != service.cfg.PostLogoutRedirectURI || provider.endSessionState != result.State {
		t.Fatalf("end-session arguments wrong: %+v", provider)
	}
	if result.URL == "" || strings.Contains(result.URL, "access-secret") || strings.Contains(result.URL, "refresh-secret") {
		t.Fatalf("logout URL leaked token material: %q", result.URL)
	}
}

func TestCallbackStoresEncryptedIDTokenForLogoutHint(t *testing.T) {
	service, provider, store, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	loginResult, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
	if e != nil {
		t.Fatal(e)
	}
	hash := sha256.Sum256([]byte(loginResult.SessionID))
	stored, e := store.Get(context.Background(), hash[:])
	if e != nil {
		t.Fatal(e)
	}
	if len(stored.IDTokenEnc) == 0 || strings.Contains(string(stored.IDTokenEnc), "id-token") {
		t.Fatalf("ID token not encrypted at rest: %x", stored.IDTokenEnc)
	}
	result, e := service.Logout(context.Background(), loginResult.SessionID, loginResult.CSRF)
	if e != nil {
		t.Fatal(e)
	}
	if provider.endSessionHint != "id-token" {
		t.Fatalf("opaque ID token was not offered as hint: %q", provider.endSessionHint)
	}
	if !result.SSOLogout {
		t.Fatal("SSO logout URL not reported")
	}
}

func TestLogoutOmitsExpiredAndOversizedIDTokenHints(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token func(now time.Time) string
	}{
		{name: "expired", token: func(now time.Time) string { return jwtWithExpiry("idp.test", now.Add(-time.Minute)) }},
		{name: "within skew", token: func(now time.Time) string { return jwtWithExpiry("idp.test", now.Add(10*time.Second)) }},
		{name: "oversized", token: func(time.Time) string { return strings.Repeat("a", logoutHintMaxBytes+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, provider, store, now := newFixture(t)
			provider.tokens.IDToken = tc.token(now)
			login, tx := beginLogin(t, service, provider)
			loginResult, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
			if e != nil {
				t.Fatal(e)
			}
			result, e := service.Logout(context.Background(), loginResult.SessionID, loginResult.CSRF)
			if e != nil {
				t.Fatal(e)
			}
			if provider.endSessionHint != "" {
				t.Fatalf("unsafe hint was sent: %q", provider.endSessionHint)
			}
			if !result.SSOLogout || len(store.sessions) != 0 {
				t.Fatalf("client_id-only fallback failed: %+v sessions=%d", result, len(store.sessions))
			}
		})
	}
	// A parseable token that is still valid is sent unchanged.
	_, _, _, now := newFixture(t)
	valid := jwtWithExpiry("idp.test", now.Add(time.Hour))
	if got := logoutHint(valid, now); got != valid {
		t.Fatalf("valid hint dropped: %q", got)
	}
	if got := logoutHint("opaque-token", now); got != "opaque-token" {
		t.Fatalf("opaque hint dropped: %q", got)
	}
	if got := logoutHint("", now); got != "" {
		t.Fatalf("empty hint became %q", got)
	}
}

func jwtWithExpiry(issuer string, expires time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payload, _ := json.Marshal(map[string]any{"iss": issuer, "sub": "user-1", "exp": expires.Unix()})
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func TestLogoutDegradesWhenEndSessionUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		url  string
	}{
		{name: "provider error", err: ports.ErrUnavailable},
		{name: "no endpoint", url: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, provider, store, _ := newFixture(t)
			login, tx := beginLogin(t, service, provider)
			loginResult, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
			if e != nil {
				t.Fatal(e)
			}
			provider.endSessionErr, provider.endSessionURL = tc.err, tc.url
			result, e := service.Logout(context.Background(), loginResult.SessionID, loginResult.CSRF)
			if e != nil {
				t.Fatalf("local logout failed: %v", e)
			}
			if result.SSOLogout || result.URL != "" {
				t.Fatalf("unavailable SSO logout reported success: %+v", result)
			}
			if len(store.sessions) != 0 {
				t.Fatal("local logout did not delete the session")
			}
		})
	}
}

func TestLogoutDeleteFailureKeepsSessionAndSkipsSSO(t *testing.T) {
	service, provider, store, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	loginResult, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
	if e != nil {
		t.Fatal(e)
	}
	store.failDelete = true
	if _, e := service.Logout(context.Background(), loginResult.SessionID, loginResult.CSRF); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("delete failure not reported: %v", e)
	}
	if provider.endSessionCalls != 0 {
		t.Fatal("delete failure still built an end-session URL")
	}
	store.failDelete = false
	if len(store.sessions) != 1 {
		t.Fatal("session disappeared despite delete failure")
	}
}

func TestRefreshRotatesOrPreservesIDToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refresh ports.TokenSet
		want    string
	}{
		{name: "rotate", refresh: ports.TokenSet{AccessToken: "refreshed-access", RefreshToken: "rotated-refresh", IDToken: "new-id-token", TokenType: "Bearer"}, want: "new-id-token"},
		{name: "preserve", refresh: ports.TokenSet{AccessToken: "refreshed-access", RefreshToken: "rotated-refresh", TokenType: "Bearer"}, want: "id-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, provider, store, now := newFixture(t)
			login, tx := beginLogin(t, service, provider)
			loginResult, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
			if e != nil {
				t.Fatal(e)
			}
			tc.refresh.ExpiresAt = now.Add(20 * time.Minute)
			provider.refreshTokens = tc.refresh
			service.now = func() time.Time { return now.Add(10 * time.Minute) }
			if _, e := service.Authorize(context.Background(), loginResult.SessionID, loginResult.CSRF, false); e != nil {
				t.Fatal(e)
			}
			hash := sha256.Sum256([]byte(loginResult.SessionID))
			stored, e := store.Get(context.Background(), hash[:])
			if e != nil {
				t.Fatal(e)
			}
			plain, e := service.open(stored.IDTokenEnc, service.sessionAAD(hash[:]))
			if e != nil || string(plain) != tc.want {
				t.Fatalf("ID token after refresh = %q err=%v want %q", plain, e, tc.want)
			}
			if strings.Contains(string(stored.IDTokenEnc), tc.want) {
				t.Fatal("ID token stored in plaintext")
			}
		})
	}
}

func TestStoreFailureRevokesAndReturnsUnavailable(t *testing.T) {
	service, provider, store, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	store.failCreate = true
	if _, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code"); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("store failure not unavailable: %v", e)
	}
	if len(provider.revoked) != 1 || provider.revoked[0] != "refresh-secret" {
		t.Fatalf("store failure did not revoke: %#v", provider.revoked)
	}
}

func TestTokensAreNotWrittenToLogs(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	service, provider, _, _ := newFixture(t)
	login, tx := beginLogin(t, service, provider)
	if _, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code"); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(logs.String(), "access-secret") || strings.Contains(logs.String(), "refresh-secret") || strings.Contains(logs.String(), "id-token") {
		t.Fatal("token material appeared in logs")
	}
}

func TestSessionKeyMustBe32Bytes(t *testing.T) {
	cfg := testConfig()
	cfg.SessionKey = []byte("short")
	if _, e := New(cfg, &fakeProvider{}, newMemStore()); e == nil {
		t.Fatal("short key accepted")
	}
}

func TestInsecureCookieOptIn(t *testing.T) {
	cfg := testConfig()
	cfg.InsecureCookie = true
	service, e := New(cfg, &fakeProvider{}, newMemStore())
	if e != nil {
		t.Fatal(e)
	}
	if service.CookieSecure() {
		t.Fatal("explicit insecure cookie opt-in ignored")
	}
}

func TestCookieValueIsURLSafe(t *testing.T) {
	service, provider, _, _ := newFixture(t)
	login, _ := beginLogin(t, service, provider)
	if _, e := base64.RawURLEncoding.DecodeString(login.Cookie); e != nil {
		t.Fatalf("cookie is not URL-safe base64: %v", e)
	}
}

func loggedIn(t *testing.T, service *Service, provider *fakeProvider) (string, string) {
	t.Helper()
	login, tx := beginLogin(t, service, provider)
	result, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
	if e != nil {
		t.Fatal(e)
	}
	return result.SessionID, result.CSRF
}

func TestAuthorizeRequiresCSRFForUnsafeMethods(t *testing.T) {
	service, provider, _, _ := newFixture(t)
	sessionID, csrf := loggedIn(t, service, provider)
	if _, e := service.Authorize(context.Background(), sessionID, "", true); !errors.Is(e, ErrCSRF) {
		t.Fatalf("missing CSRF accepted: %v", e)
	}
	if _, e := service.Authorize(context.Background(), sessionID, "wrong", true); !errors.Is(e, ErrCSRF) {
		t.Fatalf("wrong CSRF accepted: %v", e)
	}
	token, e := service.Authorize(context.Background(), sessionID, csrf, true)
	if e != nil || token != "access-secret" {
		t.Fatalf("valid CSRF rejected: %q %v", token, e)
	}
	if _, e := service.Authorize(context.Background(), sessionID, "", false); e != nil {
		t.Fatalf("safe method requires CSRF: %v", e)
	}
}

func TestAuthorizeRefreshesAndRotatesTokens(t *testing.T) {
	service, provider, store, now := newFixture(t)
	provider.tokens.ExpiresAt = now.Add(5 * time.Second)
	sessionID, _ := loggedIn(t, service, provider)
	token, e := service.Authorize(context.Background(), sessionID, "", false)
	if e != nil || token != "refreshed-access" {
		t.Fatalf("refresh not used: %q %v", token, e)
	}
	if provider.refreshCalls != 1 || len(provider.refreshed) != 1 || provider.refreshed[0] != "refresh-secret" {
		t.Fatalf("refresh rotation wrong: %#v", provider.refreshed)
	}
	hash := sha256.Sum256([]byte(sessionID))
	stored := store.sessions[string(hash[:])]
	if strings.Contains(string(stored.AccessTokenEnc), "refreshed-access") || strings.Contains(string(stored.RefreshTokenEnc), "rotated-refresh") {
		t.Fatal("rotated tokens stored in plaintext")
	}
}

func TestAuthorizeSerializesConcurrentRefresh(t *testing.T) {
	service, provider, _, now := newFixture(t)
	provider.tokens.ExpiresAt = now.Add(5 * time.Second)
	provider.refreshDelay = 20 * time.Millisecond
	sessionID, _ := loggedIn(t, service, provider)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, e := service.Authorize(context.Background(), sessionID, "", false)
			if e != nil {
				errs <- e
				return
			}
			if token != "refreshed-access" {
				errs <- errors.New("unexpected token")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if provider.refreshCalls != 1 {
		t.Fatalf("concurrent refresh consumed token %d times", provider.refreshCalls)
	}
}

func TestAuthorizeExpiredSessionAndRefreshFailure(t *testing.T) {
	service, provider, store, now := newFixture(t)
	sessionID, _ := loggedIn(t, service, provider)
	hash := sha256.Sum256([]byte(sessionID))
	expired := store.sessions[string(hash[:])]
	expired.ExpiresAt = now.Add(-time.Minute)
	store.sessions[string(hash[:])] = expired
	if _, e := service.Authorize(context.Background(), sessionID, "", false); !errors.Is(e, ErrUnauthenticated) {
		t.Fatalf("expired session authorized: %v", e)
	}

	service, provider, _, now = newFixture(t)
	provider.tokens.ExpiresAt = now.Add(5 * time.Second)
	provider.refreshErr = ports.ErrUnauthorized
	sessionID, _ = loggedIn(t, service, provider)
	if _, e := service.Authorize(context.Background(), sessionID, "", false); !errors.Is(e, ErrUnauthenticated) {
		t.Fatalf("refresh failure not fail-closed: %v", e)
	}
}

func TestInvalidateDeletesSession(t *testing.T) {
	service, provider, store, _ := newFixture(t)
	sessionID, _ := loggedIn(t, service, provider)
	if e := service.Invalidate(context.Background(), sessionID); e != nil {
		t.Fatal(e)
	}
	if len(store.sessions) != 0 {
		t.Fatal("invalidate did not delete session")
	}
}

func TestOrganizationLoginProvisionsAndUsesOrganizationToken(t *testing.T) {
	now := time.Unix(1800000000, 0)
	provider := &fakeProvider{
		authURL:       "https://idp.test/oidc/auth",
		tokens:        ports.TokenSet{AccessToken: "global-access", RefreshToken: "refresh-secret", IDToken: "id-token", TokenType: "Bearer", ExpiresAt: now.Add(5 * time.Minute)},
		subject:       ports.Subject{Issuer: "https://idp.test/oidc", Subject: "user-1"},
		refreshTokens: ports.TokenSet{AccessToken: "organization-access", RefreshToken: "rotated-refresh", TokenType: "Bearer", ExpiresAt: now.Add(5 * time.Minute), Scopes: []string{"drive.read", "drive.write"}},
	}
	store, provisioner := newMemStore(), &fakeProvisioner{}
	cfg := testConfig()
	cfg.Scopes = append(cfg.Scopes, organizationsScope, "drive.read", "drive.write")
	cfg.OrganizationScoped = true
	cfg.Provisioner = provisioner
	service, e := New(cfg, provider, store)
	if e != nil {
		t.Fatal(e)
	}
	service.now = func() time.Time { return now }
	login, tx := beginLogin(t, service, provider)
	result, e := service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code")
	if e != nil {
		t.Fatal(e)
	}
	if provisioner.calls != 1 || provisioner.userID != "user-1" || provisioner.roleName != ownerRoleName {
		t.Fatalf("provisioning inputs wrong: %+v", provisioner)
	}
	if provisioner.name == "" || strings.Contains(provisioner.name, "user-1") {
		t.Fatalf("organization name is not opaque: %q", provisioner.name)
	}
	if provider.refreshCalls != 1 || len(provider.refreshedOrgs) != 1 || provider.refreshedOrgs[0] != "org-1" {
		t.Fatalf("organization refresh not used: calls=%d orgs=%v", provider.refreshCalls, provider.refreshedOrgs)
	}
	session := store.sessions[string(sha256Sum(result.SessionID))]
	if session.OrganizationID != "org-1" {
		t.Fatalf("session organization missing: %q", session.OrganizationID)
	}
	plain, e := service.open(session.AccessTokenEnc, service.sessionAAD(session.Hash))
	if e != nil || string(plain) != "organization-access" {
		t.Fatalf("stored token is not organization-scoped: %q %v", plain, e)
	}
	if _, e = service.Authorize(context.Background(), result.SessionID, "", false); e != nil {
		t.Fatalf("authorize failed: %v", e)
	}
	// A subsequent refresh must keep requesting the same organization.
	session.AccessExpiresAt = now
	store.sessions[string(session.Hash)] = session
	if _, e = service.Authorize(context.Background(), result.SessionID, "", false); e != nil {
		t.Fatal(e)
	}
	if len(provider.refreshedOrgs) != 2 || provider.refreshedOrgs[1] != "org-1" {
		t.Fatalf("later refresh lost organization: %v", provider.refreshedOrgs)
	}
}

func TestOrganizationLoginFailsClosedWithoutOrganizationToken(t *testing.T) {
	now := time.Unix(1800000000, 0)
	provider := &fakeProvider{
		authURL:    "https://idp.test/oidc/auth",
		tokens:     ports.TokenSet{AccessToken: "global-access", RefreshToken: "refresh-secret", IDToken: "id-token", TokenType: "Bearer", ExpiresAt: now.Add(5 * time.Minute)},
		subject:    ports.Subject{Issuer: "https://idp.test/oidc", Subject: "user-1"},
		refreshErr: errors.New("organization token unavailable"),
	}
	store := newMemStore()
	cfg := testConfig()
	cfg.Scopes = append(cfg.Scopes, organizationsScope)
	cfg.OrganizationScoped = true
	cfg.Provisioner = &fakeProvisioner{}
	service, e := New(cfg, provider, store)
	if e != nil {
		t.Fatal(e)
	}
	service.now = func() time.Time { return now }
	login, tx := beginLogin(t, service, provider)
	if _, e = service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code"); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("organization failure was not fail closed: %v", e)
	}
	if len(store.sessions) != 0 {
		t.Fatal("session was created without an organization token")
	}
	if len(provider.revoked) == 0 || provider.revoked[0] != "refresh-secret" {
		t.Fatalf("tokens were not revoked: %v", provider.revoked)
	}
}

func TestInteractiveProofIsBoundToMethodPathAndTime(t *testing.T) {
	service, _, _, now := newFixture(t)
	proof := service.InteractiveProof("POST", "/v2/share-requests/r/approve")
	if !service.VerifyInteractiveProof("POST", "/v2/share-requests/r/approve", proof) {
		t.Fatal("valid proof rejected")
	}
	if service.VerifyInteractiveProof("GET", "/v2/share-requests/r/approve", proof) ||
		service.VerifyInteractiveProof("POST", "/v2/share-requests/other/approve", proof) {
		t.Fatal("proof accepted for a different request")
	}
	service.now = func() time.Time { return now.Add(proofTTL + time.Minute) }
	if service.VerifyInteractiveProof("POST", "/v2/share-requests/r/approve", proof) {
		t.Fatal("expired proof accepted")
	}
}

func sha256Sum(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func TestOrganizationLoginRejectsTokenWithoutDriveScopes(t *testing.T) {
	now := time.Unix(1800000000, 0)
	provider := &fakeProvider{
		authURL:       "https://idp.test/oidc/auth",
		tokens:        ports.TokenSet{AccessToken: "global-access", RefreshToken: "refresh-secret", IDToken: "id-token", TokenType: "Bearer", ExpiresAt: now.Add(5 * time.Minute)},
		subject:       ports.Subject{Issuer: "https://idp.test/oidc", Subject: "user-1"},
		refreshTokens: ports.TokenSet{AccessToken: "organization-access", RefreshToken: "rotated-refresh", TokenType: "Bearer", ExpiresAt: now.Add(5 * time.Minute)},
	}
	store := newMemStore()
	cfg := testConfig()
	cfg.Scopes = append(cfg.Scopes, organizationsScope, "drive.read", "drive.write")
	cfg.OrganizationScoped = true
	cfg.Provisioner = &fakeProvisioner{}
	service, e := New(cfg, provider, store)
	if e != nil {
		t.Fatal(e)
	}
	service.now = func() time.Time { return now }
	login, tx := beginLogin(t, service, provider)
	if _, e = service.CompleteLogin(context.Background(), login.Cookie, tx.State, "code"); !errors.Is(e, ErrOrganizationScope) {
		t.Fatalf("missing drive scopes were not rejected: %v", e)
	}
	if len(store.sessions) != 0 {
		t.Fatal("session created with an unscoped organization token")
	}
}
