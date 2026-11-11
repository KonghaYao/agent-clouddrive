package identity

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

type logtoFixture struct {
	server          *httptest.Server
	key, rotated    *rsa.PrivateKey
	kid, rotatedKid string
	jwksKey         *rsa.PrivateKey
	jwksKid         string
	discoveryIssuer string
	now             time.Time
	discoveryCalls  atomic.Int64
	jwksCalls       atomic.Int64
	tokenCalls      atomic.Int64
	revokeCalls     atomic.Int64
	lastForm        url.Values
}

func newLogtoFixture(t *testing.T) *logtoFixture {
	t.Helper()
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	rotated, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	f := &logtoFixture{key: key, rotated: rotated, kid: "kid-1", rotatedKid: "kid-2", jwksKey: key, jwksKid: "kid-1", now: time.Unix(1800000000, 0)}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oidc/.well-known/openid-configuration":
			f.discoveryCalls.Add(1)
			issuer := f.discoveryIssuer
			if issuer == "" {
				issuer = f.server.URL + "/oidc"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 issuer,
				"authorization_endpoint": f.server.URL + "/oidc/auth",
				"token_endpoint":         f.server.URL + "/oidc/token",
				"jwks_uri":               f.server.URL + "/oidc/jwks",
				"revocation_endpoint":    f.server.URL + "/oidc/revoke",
				"end_session_endpoint":   f.server.URL + "/oidc/session/end",
			})
		case "/oidc/jwks":
			f.jwksCalls.Add(1)
			n := base64.RawURLEncoding.EncodeToString(f.jwksKey.N.Bytes())
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
				"kty": "RSA", "kid": f.jwksKid, "use": "sig", "alg": "RS256", "n": n, "e": "AQAB",
			}}})
		case "/oidc/token":
			f.tokenCalls.Add(1)
			id, secret, ok := r.BasicAuth()
			if !ok || id != "web-app" || secret != "client-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if e := r.ParseForm(); e != nil {
				t.Error(e)
			}
			f.lastForm = r.Form
			if r.Form.Get("grant_type") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			idToken := f.sign(f.kid, map[string]any{
				"iss": f.server.URL + "/oidc", "sub": "user-1", "aud": "web-app", "nonce": "id-nonce",
				"exp": f.now.Unix() + 60, "iat": f.now.Unix(),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-token", "refresh_token": "refresh-token", "id_token": idToken,
				"token_type": "Bearer", "expires_in": 300,
			})
		case "/oidc/revoke":
			f.revokeCalls.Add(1)
			_, _, ok := r.BasicAuth()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = r.ParseForm()
			if r.Form.Get("token") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	f.discoveryIssuer = f.server.URL + "/oidc"
	t.Cleanup(f.server.Close)
	return f
}

func (f *logtoFixture) sign(kid string, claims map[string]any) string {
	key := f.key
	if kid == f.rotatedKid {
		key = f.rotated
	}
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid})
	body, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	sum := sha256.Sum256([]byte(signingInput))
	signature, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func (f *logtoFixture) newLogto(t *testing.T) *Logto {
	t.Helper()
	l, e := NewLogto(LogtoConfig{
		Issuer:       f.server.URL + "/oidc",
		ClientID:     "web-app",
		ClientSecret: "client-secret",
		Audience:     "https://drive.test/v2",
		RedirectURI:  "https://drive.test/drive/auth/callback",
		Scopes:       []string{"openid", "profile", "drive.read", "offline_access"},
		ClockSkew:    30 * time.Second,
		CacheTTL:     time.Hour,
		Now:          func() time.Time { return f.now },
	})
	if e != nil {
		t.Fatal(e)
	}
	return l
}

func (f *logtoFixture) claims() map[string]any {
	return map[string]any{
		"iss": f.server.URL + "/oidc", "sub": "user-1", "aud": []string{"https://drive.test/v2"},
		"scope": "drive.read drive.write", "organization_id": "org-1", "azp": "web-app",
		"exp": f.now.Unix() + 60, "iat": f.now.Unix(), "nbf": f.now.Unix(),
	}
}

func TestLogtoValidatesAccessTokenAndOrganization(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	raw := f.sign(f.kid, f.claims())
	subject, e := l.ValidateToken(context.Background(), raw, ports.TokenRequirements{
		Scopes: []string{"drive.read"}, Resource: "https://drive.test/v2",
		RequireOrganization: true, OrganizationID: "org-1",
	})
	if e != nil || subject.Subject != "user-1" || subject.OrganizationID != "org-1" || subject.ClientID != "web-app" {
		t.Fatalf("valid token rejected: %+v %v", subject, e)
	}
	if f.discoveryCalls.Load() != 1 || f.jwksCalls.Load() != 1 {
		t.Fatalf("discovery/JWKS were not cached: %d/%d", f.discoveryCalls.Load(), f.jwksCalls.Load())
	}
}

func TestLogtoRejectsInvalidAccessTokenClaims(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	base := f.claims()
	cases := map[string]map[string]any{
		"issuer":           {"iss": "https://wrong.test/oidc"},
		"audience":         {"aud": []string{"https://wrong.test/v2"}},
		"expired":          {"exp": f.now.Unix() - 31},
		"not-yet-valid":    {"nbf": f.now.Unix() + 60},
		"issued-in-future": {"iat": f.now.Unix() + 60},
		"scope":            {"scope": "drive.read"},
		"missing-org":      {"organization_id": ""},
		"wrong-org":        {"organization_id": "org-2"},
		"unsafe-subject":   {"sub": "../user"},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			claims := map[string]any{}
			for key, value := range base {
				claims[key] = value
			}
			for key, value := range change {
				claims[key] = value
			}
			_, e := l.ValidateToken(context.Background(), f.sign(f.kid, claims), ports.TokenRequirements{
				Scopes: []string{"drive.read", "drive.write"}, Resource: "https://drive.test/v2",
				RequireOrganization: true, OrganizationID: "org-1",
			})
			if !errors.Is(e, ports.ErrUnauthorized) {
				t.Fatalf("invalid %s accepted: %v", name, e)
			}
		})
	}
}

func TestLogtoRefreshesJWKSOnUnknownKeyID(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	_, e := l.ValidateToken(context.Background(), f.sign(f.kid, f.claims()), ports.TokenRequirements{Scopes: []string{"drive.read"}})
	if e != nil {
		t.Fatal(e)
	}
	f.jwksKey, f.jwksKid = f.rotated, f.rotatedKid
	subject, e := l.ValidateToken(context.Background(), f.sign(f.rotatedKid, f.claims()), ports.TokenRequirements{Scopes: []string{"drive.read"}})
	if e != nil || subject.Subject != "user-1" {
		t.Fatalf("rotated key not refreshed: %+v %v", subject, e)
	}
	if f.jwksCalls.Load() != 2 {
		t.Fatalf("expected one forced refresh, got %d JWKS calls", f.jwksCalls.Load())
	}
}

func TestLogtoRejectsWrongAlgorithmAndIssuerMismatch(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	header, _ := json.Marshal(map[string]string{"alg": "HS256", "kid": f.kid})
	claims, _ := json.Marshal(f.claims())
	raw := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims) + ".AAAA"
	if _, e := l.ValidateToken(context.Background(), raw, ports.TokenRequirements{}); !errors.Is(e, ports.ErrUnauthorized) {
		t.Fatalf("HS256 accepted: %v", e)
	}

	f.discoveryIssuer = "https://wrong.test/oidc"
	f.discoveryCalls.Store(0)
	f2 := f.newLogto(t)
	if _, e := f2.ValidateToken(context.Background(), f.sign(f.kid, f.claims()), ports.TokenRequirements{}); e == nil {
		t.Fatal("issuer mismatch accepted")
	}
}

func TestLogtoAuthorizationAndTokenExchange(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	authURL, e := l.AuthorizationURL(context.Background(), "state-1", "nonce-1", "challenge-1", "https://drive.test/drive/auth/callback")
	if e != nil {
		t.Fatal(e)
	}
	parsed, e := url.Parse(authURL)
	if e != nil {
		t.Fatal(e)
	}
	query := parsed.Query()
	for key, want := range map[string]string{
		"response_type": "code", "client_id": "web-app", "redirect_uri": "https://drive.test/drive/auth/callback",
		"state": "state-1", "nonce": "nonce-1", "code_challenge": "challenge-1",
		"code_challenge_method": "S256", "resource": "https://drive.test/v2",
	} {
		if query.Get(key) != want {
			t.Fatalf("%s=%q, want %q", key, query.Get(key), want)
		}
	}
	tokens, e := l.Exchange(context.Background(), "code-1", "verifier-1", "https://drive.test/drive/auth/callback")
	if e != nil || tokens.AccessToken != "access-token" || tokens.RefreshToken != "refresh-token" || tokens.IDToken == "" ||
		tokens.ExpiresAt.Sub(f.now) != 300*time.Second {
		t.Fatalf("exchange wrong: %+v %v", tokens, e)
	}
	if f.tokenCalls.Load() != 1 {
		t.Fatalf("token calls=%d", f.tokenCalls.Load())
	}
	for key, want := range map[string]string{
		"grant_type": "authorization_code", "code": "code-1", "code_verifier": "verifier-1",
		"redirect_uri": "https://drive.test/drive/auth/callback",
	} {
		if f.lastForm.Get(key) != want {
			t.Fatalf("token form %s=%q, want %q", key, f.lastForm.Get(key), want)
		}
	}
	if f.lastForm.Get("client_secret") != "" {
		t.Fatal("client secret must use HTTP Basic auth, not the form body")
	}
}

func TestLogtoRefreshGrant(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	tokens, e := l.Refresh(context.Background(), "refresh-token", "org-1")
	if e != nil || tokens.AccessToken != "access-token" || f.lastForm.Get("grant_type") != "refresh_token" ||
		f.lastForm.Get("refresh_token") != "refresh-token" || f.lastForm.Get("resource") != "https://drive.test/v2" || f.lastForm.Get("organization_id") != "org-1" {
		t.Fatalf("refresh failed: %+v form=%v err=%v", tokens, f.lastForm, e)
	}
	if f.lastForm.Get("client_secret") != "" {
		t.Fatal("refresh leaked client secret into form")
	}
}

func TestLogtoValidatesIDTokenNonce(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	idToken := f.sign(f.kid, map[string]any{
		"iss": f.server.URL + "/oidc", "sub": "user-1", "aud": "web-app", "nonce": "nonce-1",
		"exp": f.now.Unix() + 60, "iat": f.now.Unix(),
	})
	subject, e := l.ValidateIDToken(context.Background(), idToken, "nonce-1")
	if e != nil || subject.Subject != "user-1" {
		t.Fatalf("valid ID token rejected: %+v %v", subject, e)
	}
	if _, e := l.ValidateIDToken(context.Background(), idToken, "wrong"); !errors.Is(e, ports.ErrUnauthorized) {
		t.Fatalf("wrong nonce accepted: %v", e)
	}
}

func TestLogtoRevokeAndEndSession(t *testing.T) {
	f := newLogtoFixture(t)
	l := f.newLogto(t)
	if e := l.Revoke(context.Background(), "refresh-token"); e != nil {
		t.Fatal(e)
	}
	if f.revokeCalls.Load() != 1 {
		t.Fatalf("revoke calls=%d", f.revokeCalls.Load())
	}
	end, e := l.EndSessionURL(context.Background(), "id-token", "https://drive.test/drive/", "state")
	if e != nil || !strings.HasPrefix(end, f.server.URL+"/oidc/session/end?") {
		t.Fatalf("end session URL wrong: %q %v", end, e)
	}
	parsed, e := url.Parse(end)
	if e != nil {
		t.Fatal(e)
	}
	query := parsed.Query()
	if query.Get("client_id") != "web-app" || query.Get("id_token_hint") != "id-token" ||
		query.Get("post_logout_redirect_uri") != "https://drive.test/drive/" || query.Get("state") != "state" {
		t.Fatalf("end session parameters wrong: %v", query)
	}
	// client_id-only is the documented fallback for old or expired sessions.
	fallback, e := l.EndSessionURL(context.Background(), "", "https://drive.test/drive/", "state-2")
	if e != nil || !strings.HasPrefix(fallback, f.server.URL+"/oidc/session/end?") || strings.Contains(fallback, "id_token_hint") {
		t.Fatalf("client_id-only end session URL wrong: %q %v", fallback, e)
	}
}

func TestLogtoAPIRequiresOrganizationAndDriveAudience(t *testing.T) {
	f := newLogtoFixture(t)
	api, e := NewLogtoAPI(LogtoConfig{
		Issuer: f.server.URL + "/oidc", Audience: "https://drive.test/v2",
		CacheTTL: time.Hour, Now: func() time.Time { return f.now },
	})
	if e != nil {
		t.Fatal(e)
	}
	valid := f.sign(f.kid, f.claims())
	subject, e := api.ValidateToken(context.Background(), valid, ports.TokenRequirements{
		Resource: "https://drive.test/v2", Scopes: []string{"drive.read"}, RequireOrganization: true,
	})
	if e != nil || subject.OrganizationID != "org-1" {
		t.Fatalf("valid organization token rejected: %+v %v", subject, e)
	}
	for name, change := range map[string]map[string]any{
		"wrong-audience":  {"aud": []string{"https://wrong.test/v2"}},
		"no-organization": {"organization_id": ""},
		"wrong-scope":     {"scope": "drive.read"},
		"expired":         {"exp": f.now.Unix() - 60},
	} {
		t.Run(name, func(t *testing.T) {
			claims := f.claims()
			for key, value := range change {
				claims[key] = value
			}
			_, e := api.ValidateToken(context.Background(), f.sign(f.kid, claims), ports.TokenRequirements{
				Resource: "https://drive.test/v2", Scopes: []string{"drive.read", "drive.write"}, RequireOrganization: true,
			})
			if !errors.Is(e, ports.ErrUnauthorized) {
				t.Fatalf("%s accepted: %v", name, e)
			}
		})
	}
	tampered := valid[:len(valid)-4] + "AAAA"
	if _, e := api.ValidateToken(context.Background(), tampered, ports.TokenRequirements{Resource: "https://drive.test/v2", RequireOrganization: true}); !errors.Is(e, ports.ErrUnauthorized) {
		t.Fatalf("tampered token accepted: %v", e)
	}
}
