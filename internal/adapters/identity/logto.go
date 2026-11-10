package identity

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// LogtoConfig configures the first-party Logto Web app used by the optional
// BFF. It is intentionally independent from the v1 Keycloak Configuration.
type LogtoConfig struct {
	Issuer, ClientID, ClientSecret, Audience, RedirectURI string
	Scopes                                                []string
	Client                                                *http.Client
	ClockSkew                                             time.Duration
	CacheTTL                                              time.Duration
	Now                                                   func() time.Time
}

type logtoEndpoints struct {
	Authorization, Token, JWKS, Revocation, EndSession string
}

type logtoDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	RevocationEndpoint    string `json:"revocation_endpoint"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

type logtoClaims struct {
	Issuer          string          `json:"iss"`
	Subject         string          `json:"sub"`
	Audience        json.RawMessage `json:"aud"`
	Scope           string          `json:"scope"`
	Expires         int64           `json:"exp"`
	NotBefore       int64           `json:"nbf"`
	IssuedAt        int64           `json:"iat"`
	Nonce           string          `json:"nonce"`
	OrganizationID  string          `json:"organization_id"`
	AuthorizedParty string          `json:"azp"`
	ClientID        string          `json:"client_id"`
}

type logtoVerifyOptions struct {
	Audience            string
	Scopes              []string
	RequireOrganization bool
	OrganizationID      string
	Nonce               string
	RequireNonce        bool
}

type logtoTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	IDToken          string `json:"id_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// Logto verifies Logto-issued JWTs against cached discovery/JWKS metadata and
// performs authorization-code/refresh/revocation requests. It never calls the
// Logto Management API.
type Logto struct {
	cfg    LogtoConfig
	client *http.Client

	endpointMu sync.Mutex
	endpoints  *logtoEndpoints
	endpointAt time.Time

	keyMu sync.Mutex
	keys  map[string]*rsa.PublicKey
	keyAt time.Time
}

func NewLogto(cfg LogtoConfig) (*Logto, error) {
	if !validURL(cfg.Issuer) || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.Audience == "" || cfg.RedirectURI == "" || !validURL(cfg.RedirectURI) {
		return nil, ports.ErrInvalid
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.ClockSkew < 0 || cfg.ClockSkew > time.Minute {
		return nil, ports.ErrInvalid
	}
	if cfg.ClockSkew == 0 {
		cfg.ClockSkew = 30 * time.Second
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 5 * time.Minute
	}
	if cfg.CacheTTL < 10*time.Second || cfg.CacheTTL > time.Hour {
		return nil, ports.ErrInvalid
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	client := &http.Client{Timeout: 15 * time.Second}
	if cfg.Client != nil {
		*client = *cfg.Client
		if client.Timeout == 0 {
			client.Timeout = 15 * time.Second
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Logto{cfg: cfg, client: client}, nil
}

func (l *Logto) validEndpoint(raw string) bool {
	if !validURL(raw) {
		return false
	}
	u, _ := url.Parse(raw)
	issuer, _ := url.Parse(l.cfg.Issuer)
	if issuer.Scheme == "https" && u.Scheme != "https" {
		return false
	}
	return true
}

func (l *Logto) discover(ctx context.Context) (logtoEndpoints, error) {
	l.endpointMu.Lock()
	defer l.endpointMu.Unlock()
	if l.endpoints != nil && l.cfg.Now().Sub(l.endpointAt) < l.cfg.CacheTTL {
		return *l.endpoints, nil
	}
	var doc logtoDiscovery
	if e := l.getJSON(ctx, l.cfg.Issuer+"/.well-known/openid-configuration", &doc); e != nil {
		return logtoEndpoints{}, e
	}
	if strings.TrimRight(doc.Issuer, "/") != l.cfg.Issuer ||
		!l.validEndpoint(doc.AuthorizationEndpoint) || !l.validEndpoint(doc.TokenEndpoint) || !l.validEndpoint(doc.JWKSURI) {
		return logtoEndpoints{}, ports.ErrIntegrity
	}
	if doc.RevocationEndpoint != "" && !l.validEndpoint(doc.RevocationEndpoint) {
		return logtoEndpoints{}, ports.ErrIntegrity
	}
	if doc.EndSessionEndpoint != "" && !l.validEndpoint(doc.EndSessionEndpoint) {
		return logtoEndpoints{}, ports.ErrIntegrity
	}
	ep := logtoEndpoints{
		Authorization: doc.AuthorizationEndpoint,
		Token:         doc.TokenEndpoint,
		JWKS:          doc.JWKSURI,
		Revocation:    doc.RevocationEndpoint,
		EndSession:    doc.EndSessionEndpoint,
	}
	l.endpoints = &ep
	l.endpointAt = l.cfg.Now()
	return ep, nil
}

func (l *Logto) getJSON(ctx context.Context, endpoint string, out any) error {
	request, e := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if e != nil {
		return ports.ErrInvalid
	}
	request.Header.Set("Accept", "application/json")
	response, e := l.client.Do(request)
	if e != nil {
		return ports.ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return ports.ErrUnavailable
	}
	body, e := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
	if e != nil || len(body) > 2<<20 {
		return ports.ErrUnavailable
	}
	if json.Unmarshal(body, out) != nil {
		return ports.ErrIntegrity
	}
	return nil
}

func (l *Logto) loadKeys(ctx context.Context, force bool) (map[string]*rsa.PublicKey, error) {
	l.keyMu.Lock()
	defer l.keyMu.Unlock()
	if !force && l.keys != nil && l.cfg.Now().Sub(l.keyAt) < l.cfg.CacheTTL {
		return l.keys, nil
	}
	ep, e := l.discover(ctx)
	if e != nil {
		return nil, e
	}
	var jwks struct {
		Keys []struct {
			Type      string `json:"kty"`
			Use       string `json:"use"`
			Algorithm string `json:"alg"`
			KeyID     string `json:"kid"`
			N         string `json:"n"`
			E         string `json:"e"`
		} `json:"keys"`
	}
	if e = l.getJSON(ctx, ep.JWKS, &jwks); e != nil {
		return nil, e
	}
	keys := map[string]*rsa.PublicKey{}
	for _, key := range jwks.Keys {
		if key.Type != "RSA" || (key.Use != "" && key.Use != "sig") || (key.Algorithm != "" && key.Algorithm != "RS256") || key.KeyID == "" {
			continue
		}
		n, e := base64.RawURLEncoding.DecodeString(key.N)
		if e != nil || len(n) == 0 {
			continue
		}
		ex, e := base64.RawURLEncoding.DecodeString(key.E)
		if e != nil || len(ex) == 0 || len(ex) > 4 {
			continue
		}
		exponent := 0
		for _, b := range ex {
			exponent = exponent*256 + int(b)
		}
		if exponent < 3 || exponent%2 == 0 {
			continue
		}
		public := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exponent}
		if public.N.BitLen() < 2048 {
			continue
		}
		if _, exists := keys[key.KeyID]; exists {
			return nil, ports.ErrIntegrity
		}
		keys[key.KeyID] = public
	}
	if len(keys) == 0 {
		return nil, ports.ErrIntegrity
	}
	l.keys = keys
	l.keyAt = l.cfg.Now()
	return keys, nil
}

func (l *Logto) verify(ctx context.Context, raw string, options logtoVerifyOptions) (ports.Subject, error) {
	var out ports.Subject
	if len(raw) > 64<<10 {
		return out, ports.ErrUnauthorized
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return out, ports.ErrUnauthorized
	}
	decode := base64.RawURLEncoding.DecodeString
	headerBytes, e := decode(parts[0])
	if e != nil {
		return out, ports.ErrUnauthorized
	}
	var header struct {
		Algorithm string   `json:"alg"`
		KeyID     string   `json:"kid"`
		Critical  []string `json:"crit"`
	}
	if json.Unmarshal(headerBytes, &header) != nil || header.Algorithm != "RS256" || header.KeyID == "" || len(header.Critical) > 0 {
		return out, ports.ErrUnauthorized
	}
	payload, e := decode(parts[1])
	if e != nil {
		return out, ports.ErrUnauthorized
	}
	var claims logtoClaims
	if json.Unmarshal(payload, &claims) != nil {
		return out, ports.ErrUnauthorized
	}
	keys, e := l.loadKeys(ctx, false)
	if e != nil {
		return out, e
	}
	key := keys[header.KeyID]
	if key == nil {
		keys, e = l.loadKeys(ctx, true)
		if e != nil {
			return out, e
		}
		key = keys[header.KeyID]
	}
	if key == nil {
		return out, ports.ErrUnauthorized
	}
	signature, e := decode(parts[2])
	if e != nil {
		return out, ports.ErrUnauthorized
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], signature) != nil {
		return out, ports.ErrUnauthorized
	}

	now := l.cfg.Now()
	leeway := l.cfg.ClockSkew
	if claims.Issuer != l.cfg.Issuer || !safeSubject(claims.Subject) || claims.Expires <= 0 ||
		!now.Before(time.Unix(claims.Expires, 0).Add(leeway)) ||
		(claims.NotBefore > 0 && claims.NotBefore > now.Add(leeway).Unix()) ||
		(claims.IssuedAt > 0 && claims.IssuedAt > now.Add(leeway).Unix()) ||
		!contains(stringsClaim(claims.Audience), options.Audience) {
		return out, ports.ErrUnauthorized
	}
	if options.RequireNonce && (options.Nonce == "" || claims.Nonce != options.Nonce) {
		return out, ports.ErrUnauthorized
	}
	scopes := strings.Fields(claims.Scope)
	for _, required := range options.Scopes {
		if !contains(scopes, required) {
			return out, ports.ErrUnauthorized
		}
	}
	if options.RequireOrganization {
		if claims.OrganizationID == "" || len(claims.OrganizationID) > 256 || strings.ContainsAny(claims.OrganizationID, "\x00\r\n") {
			return out, ports.ErrUnauthorized
		}
	}
	if options.OrganizationID != "" && claims.OrganizationID != options.OrganizationID {
		return out, ports.ErrUnauthorized
	}
	clientID := claims.AuthorizedParty
	if clientID == "" {
		clientID = claims.ClientID
	}
	return ports.Subject{
		Issuer:         claims.Issuer,
		Subject:        claims.Subject,
		Scopes:         scopes,
		ExpiresAt:      time.Unix(claims.Expires, 0).UTC(),
		ClientID:       clientID,
		OrganizationID: claims.OrganizationID,
	}, nil
}

// ValidateToken validates an API access token. The resource audience defaults
// to the configured Drive API audience.
func (l *Logto) ValidateToken(ctx context.Context, raw string, requirements ports.TokenRequirements) (ports.Subject, error) {
	audience := requirements.Resource
	if audience == "" {
		audience = l.cfg.Audience
	}
	if audience == "" {
		return ports.Subject{}, ports.ErrUnauthorized
	}
	return l.verify(ctx, raw, logtoVerifyOptions{
		Audience:            audience,
		Scopes:              requirements.Scopes,
		RequireOrganization: requirements.RequireOrganization,
		OrganizationID:      requirements.OrganizationID,
	})
}

// ValidateIDToken validates the login ID token, including the nonce bound to
// the encrypted transaction cookie. The audience is the Web app client ID.
func (l *Logto) ValidateIDToken(ctx context.Context, raw, nonce string) (ports.Subject, error) {
	if nonce == "" {
		return ports.Subject{}, ports.ErrUnauthorized
	}
	return l.verify(ctx, raw, logtoVerifyOptions{
		Audience:     l.cfg.ClientID,
		Nonce:        nonce,
		RequireNonce: true,
	})
}

func (l *Logto) AuthorizationURL(ctx context.Context, state, nonce, codeChallenge, redirectURI string) (string, error) {
	if state == "" || nonce == "" || codeChallenge == "" || redirectURI == "" {
		return "", ports.ErrInvalid
	}
	ep, e := l.discover(ctx)
	if e != nil {
		return "", e
	}
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {l.cfg.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {strings.Join(l.cfg.Scopes, " ")},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
	}
	if l.cfg.Audience != "" {
		query.Set("resource", l.cfg.Audience)
	}
	return ep.Authorization + "?" + query.Encode(), nil
}

func (l *Logto) postToken(ctx context.Context, endpoint string, form url.Values) (ports.TokenSet, error) {
	var out ports.TokenSet
	request, e := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if e != nil {
		return out, ports.ErrInvalid
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(l.cfg.ClientID, l.cfg.ClientSecret)
	response, e := l.client.Do(request)
	if e != nil {
		return out, ports.ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return out, ports.ErrUnauthorized
		}
		return out, ports.ErrUnavailable
	}
	body, e := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
	if e != nil || len(body) > 2<<20 {
		return out, ports.ErrUnavailable
	}
	var token logtoTokenResponse
	if json.Unmarshal(body, &token) != nil {
		return out, ports.ErrIntegrity
	}
	if token.Error != "" || token.AccessToken == "" || !strings.EqualFold(token.TokenType, "Bearer") || token.ExpiresIn <= 0 {
		return out, ports.ErrUnauthorized
	}
	return ports.TokenSet{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		IDToken:      token.IDToken,
		TokenType:    token.TokenType,
		ExpiresAt:    l.cfg.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UTC(),
	}, nil
}

func (l *Logto) Exchange(ctx context.Context, code, verifier, redirectURI string) (ports.TokenSet, error) {
	if code == "" || verifier == "" || redirectURI == "" {
		return ports.TokenSet{}, ports.ErrInvalid
	}
	ep, e := l.discover(ctx)
	if e != nil {
		return ports.TokenSet{}, e
	}
	return l.postToken(ctx, ep.Token, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	})
}

// Refresh is designed for a later BFF proxy slice; callers must keep refresh
// tokens server-side and rotate the stored ciphertext.
func (l *Logto) Refresh(ctx context.Context, refreshToken string) (ports.TokenSet, error) {
	if refreshToken == "" {
		return ports.TokenSet{}, ports.ErrInvalid
	}
	ep, e := l.discover(ctx)
	if e != nil {
		return ports.TokenSet{}, e
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	if l.cfg.Audience != "" {
		form.Set("resource", l.cfg.Audience)
	}
	return l.postToken(ctx, ep.Token, form)
}

func (l *Logto) Revoke(ctx context.Context, token string) error {
	if token == "" {
		return ports.ErrInvalid
	}
	ep, e := l.discover(ctx)
	if e != nil {
		return e
	}
	if ep.Revocation == "" {
		return nil
	}
	request, e := http.NewRequestWithContext(ctx, http.MethodPost, ep.Revocation, strings.NewReader(url.Values{"token": {token}}.Encode()))
	if e != nil {
		return ports.ErrInvalid
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(l.cfg.ClientID, l.cfg.ClientSecret)
	response, e := l.client.Do(request)
	if e != nil {
		return ports.ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return ports.ErrUnavailable
	}
	return nil
}

// EndSessionURL returns the provider logout URL when Logto exposes one. The
// BFF logout endpoint is a POST and only uses this as best-effort support for
// a future browser redirect.
func (l *Logto) EndSessionURL(idTokenHint, postLogoutRedirectURI, state string) (string, error) {
	ep, e := l.discover(context.Background())
	if e != nil {
		return "", e
	}
	if ep.EndSession == "" {
		return "", nil
	}
	query := url.Values{"client_id": {l.cfg.ClientID}}
	if idTokenHint != "" {
		query.Set("id_token_hint", idTokenHint)
	}
	if postLogoutRedirectURI != "" {
		query.Set("post_logout_redirect_uri", postLogoutRedirectURI)
	}
	if state != "" {
		query.Set("state", state)
	}
	return ep.EndSession + "?" + query.Encode(), nil
}
