// Package bff implements the optional Logto-backed browser session boundary.
// Tokens never reach the browser: the cookie is an opaque identifier, only its
// SHA-256 hash is stored, and access/refresh tokens are AES-GCM encrypted at rest.
package bff

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

var (
	ErrUnauthenticated    = errors.New("bff: unauthenticated")
	ErrInvalidTransaction = errors.New("bff: invalid login transaction")
	ErrCSRF               = errors.New("bff: csrf validation failed")
	ErrUnavailable        = errors.New("bff: unavailable")
	ErrOrganizationScope  = errors.New("bff: organization token is missing drive scopes")
)

const (
	SessionCookieName     = "drive_bff_session"
	TransactionCookieName = "drive_bff_tx"
	CSRFCookieName        = "drive_bff_csrf"
	ReauthCookieName      = "drive_bff_reauth"
	SessionCookiePath     = "/drive/"
	TransactionCookiePath = "/drive/auth"
	organizationsScope    = "urn:logto:scope:organizations"
	ownerRoleName         = "drive-owner"
	proofTTL              = 2 * time.Minute
	logoutHintMaxBytes    = 4096
	logoutHintSkew        = 30 * time.Second
	endSessionTimeout     = 5 * time.Second
	// InteractiveProofHeader carries a BFF-generated HMAC for operations that
	// require fresh browser confirmation. It is never accepted from a public
	// client because only the BFF holds the session key.
	InteractiveProofHeader = "X-Drive-Interactive-Proof"
)

var (
	transactionAAD = []byte("agent-clouddrive/bff/transaction/v1")
	sessionAADBase = []byte("agent-clouddrive/bff/session/v1:")
)

type Provider interface {
	AuthorizationURL(ctx context.Context, state, nonce, codeChallenge, redirectURI string) (string, error)
	Exchange(ctx context.Context, code, verifier, redirectURI string) (ports.TokenSet, error)
	ValidateIDToken(ctx context.Context, raw, nonce string) (ports.Subject, error)
	Refresh(ctx context.Context, refreshToken, organizationID string) (ports.TokenSet, error)
	Revoke(ctx context.Context, token string) error
	// EndSessionURL builds the RP-initiated logout URL. It returns an empty
	// string when the provider has no end_session endpoint.
	EndSessionURL(ctx context.Context, idTokenHint, postLogoutRedirectURI, state string) (string, error)
}

// OrganizationProvisioner idempotently creates a personal organization and
// assigns the user to it with the owner role.
type OrganizationProvisioner interface {
	EnsureOrganization(ctx context.Context, name, description, userID, roleName string) (string, error)
}

type SessionStore interface {
	Create(ctx context.Context, session Session) error
	Get(ctx context.Context, sessionHash []byte) (Session, error)
	Delete(ctx context.Context, sessionHash []byte) error
	// UpdateLocked serializes refresh-token rotation for one session. The
	// callback must re-check the current token expiry before refreshing.
	UpdateLocked(ctx context.Context, sessionHash []byte, fn func(Session) (Session, error)) (Session, error)
}

// OrganizationStore serializes first-login provisioning for one Logto subject
// and persists the authoritative subject-to-organization mapping.
type OrganizationStore interface {
	EnsurePersonalOrganization(ctx context.Context, issuer, subject string, ensure func(context.Context) (string, error)) (string, error)
}

type Session struct {
	Hash            []byte
	Issuer          string
	Subject         string
	OrganizationID  string
	AccessTokenEnc  []byte
	RefreshTokenEnc []byte
	IDTokenEnc      []byte
	CSRFHash        []byte
	ExpiresAt       time.Time
	AccessExpiresAt time.Time
}

type Config struct {
	Issuer, ClientID, ClientSecret, RedirectURI, Audience, PublicURL, PostLogoutRedirectURI string
	Scopes                                                                                  []string
	SessionTTL                                                                              time.Duration
	TransactionTTL                                                                          time.Duration
	SessionKey                                                                              []byte
	InsecureCookie                                                                          bool
	OrganizationScoped                                                                      bool
	Provisioner                                                                             OrganizationProvisioner
}

type Service struct {
	cfg         Config
	provider    Provider
	store       SessionStore
	orgStore    OrganizationStore
	aead        cipher.AEAD
	proofKey    []byte
	now         func() time.Time
	random      io.Reader
	refreshSkew time.Duration
}

type LoginTransaction struct {
	Cookie    string
	URL       string
	ExpiresAt time.Time
	MaxAge    int
}

type LoginResult struct {
	SessionID string
	CSRF      string
	Subject   ports.Subject
	ExpiresAt time.Time
	MaxAge    int
}

type SessionInfo struct {
	Issuer    string    `json:"issuer"`
	Subject   string    `json:"subject"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LogoutResult describes the authoritative local logout plus the optional
// browser navigation that ends the provider's single sign-on session.
type LogoutResult struct {
	URL       string
	State     string
	SSOLogout bool
}

type transaction struct {
	State     string    `json:"state"`
	Nonce     string    `json:"nonce"`
	Verifier  string    `json:"verifier"`
	ExpiresAt time.Time `json:"expires_at"`
}

func New(cfg Config, provider Provider, store SessionStore) (*Service, error) {
	if provider == nil || store == nil || len(cfg.SessionKey) != 32 || cfg.SessionTTL <= 0 || cfg.TransactionTTL <= 0 ||
		cfg.Issuer == "" || cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.RedirectURI == "" || cfg.Audience == "" {
		return nil, ports.ErrInvalid
	}
	orgStore, _ := store.(OrganizationStore)
	if cfg.OrganizationScoped {
		if cfg.Provisioner == nil || orgStore == nil || !hasScope(cfg.Scopes, organizationsScope) {
			return nil, ports.ErrInvalid
		}
	}
	block, e := aes.NewCipher(cfg.SessionKey)
	if e != nil {
		return nil, e
	}
	aead, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	proofKey := append([]byte{}, cfg.SessionKey...)
	cfg.SessionKey = nil
	return &Service{cfg: cfg, provider: provider, store: store, orgStore: orgStore, aead: aead, proofKey: proofKey, now: time.Now, random: rand.Reader, refreshSkew: 30 * time.Second}, nil
}

func hasScope(scopes []string, wanted string) bool {
	for _, scope := range scopes {
		if scope == wanted {
			return true
		}
	}
	return false
}

func (s *Service) CookieSecure() bool            { return !s.cfg.InsecureCookie }
func (s *Service) SessionTTL() time.Duration     { return s.cfg.SessionTTL }
func (s *Service) TransactionTTL() time.Duration { return s.cfg.TransactionTTL }
func (s *Service) Issuer() string                { return s.cfg.Issuer }
func (s *Service) PublicURL() string             { return s.cfg.PublicURL }

func (s *Service) seal(plain, aad []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, e := io.ReadFull(s.random, nonce); e != nil {
		return nil, e
	}
	out := []byte{1}
	out = append(out, nonce...)
	return s.aead.Seal(out, nonce, plain, aad), nil
}

func (s *Service) open(data, aad []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(data) < 1+n+s.aead.Overhead() || data[0] != 1 {
		return nil, ports.ErrIntegrity
	}
	plain, e := s.aead.Open(nil, data[1:1+n], data[1+n:], aad)
	if e != nil {
		return nil, ports.ErrIntegrity
	}
	return plain, nil
}

func (s *Service) sessionAAD(hash []byte) []byte {
	out := append([]byte{}, sessionAADBase...)
	return append(out, []byte(hex.EncodeToString(hash))...)
}

func (s *Service) token() (string, error) {
	b := make([]byte, 32)
	if _, e := io.ReadFull(s.random, b); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func safeSubject(value string) bool {
	return value != "" && len(value) <= 256 && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00\r\n")
}
func safeIssuer(value string) bool {
	return value != "" && len(value) <= 512 && !strings.ContainsAny(value, "\x00\r\n")
}

// personalOrganizationName is deterministic, non-secret and stable across
// retries. It contains no subject, email or display name.
func personalOrganizationName(issuer, subject string) string {
	sum := sha256.Sum256([]byte("agent-clouddrive/personal/v1\x00" + issuer + "\x00" + subject))
	return "CloudDrive " + hex.EncodeToString(sum[:])
}

func (s *Service) BeginLogin(ctx context.Context) (LoginTransaction, error) {
	state, e := s.token()
	if e != nil {
		return LoginTransaction{}, ErrUnavailable
	}
	nonce, e := s.token()
	if e != nil {
		return LoginTransaction{}, ErrUnavailable
	}
	verifier, e := s.token()
	if e != nil {
		return LoginTransaction{}, ErrUnavailable
	}
	tx := transaction{State: state, Nonce: nonce, Verifier: verifier, ExpiresAt: s.now().Add(s.cfg.TransactionTTL).UTC()}
	plain, e := json.Marshal(tx)
	if e != nil {
		return LoginTransaction{}, ErrUnavailable
	}
	sealed, e := s.seal(plain, transactionAAD)
	if e != nil {
		return LoginTransaction{}, ErrUnavailable
	}
	authURL, e := s.provider.AuthorizationURL(ctx, state, nonce, pkceChallenge(verifier), s.cfg.RedirectURI)
	if e != nil || authURL == "" {
		return LoginTransaction{}, ErrUnavailable
	}
	return LoginTransaction{
		Cookie:    base64.RawURLEncoding.EncodeToString(sealed),
		URL:       authURL,
		ExpiresAt: tx.ExpiresAt,
		MaxAge:    int(s.cfg.TransactionTTL / time.Second),
	}, nil
}

func (s *Service) openTransaction(cookie string) (transaction, error) {
	var tx transaction
	if cookie == "" || len(cookie) > 8192 {
		return tx, ErrInvalidTransaction
	}
	raw, e := base64.RawURLEncoding.DecodeString(cookie)
	if e != nil || len(raw) > 4096 {
		return tx, ErrInvalidTransaction
	}
	plain, e := s.open(raw, transactionAAD)
	if e != nil {
		return tx, ErrInvalidTransaction
	}
	if json.Unmarshal(plain, &tx) != nil || tx.State == "" || tx.Nonce == "" || tx.Verifier == "" || tx.ExpiresAt.IsZero() {
		return tx, ErrInvalidTransaction
	}
	return tx, nil
}

func (s *Service) CompleteLogin(ctx context.Context, txCookie, state, code string) (LoginResult, error) {
	var out LoginResult
	tx, e := s.openTransaction(txCookie)
	if e != nil {
		return out, e
	}
	if !tx.ExpiresAt.After(s.now()) || subtle.ConstantTimeCompare([]byte(tx.State), []byte(state)) != 1 || code == "" {
		return out, ErrInvalidTransaction
	}
	tokens, e := s.provider.Exchange(ctx, code, tx.Verifier, s.cfg.RedirectURI)
	if e != nil {
		log.Printf("bff: exchange failed category=%s", providerErrorCategory(e))
		return out, mapProviderError(e)
	}
	if tokens.AccessToken == "" || tokens.IDToken == "" || !strings.EqualFold(tokens.TokenType, "Bearer") ||
		tokens.ExpiresAt.IsZero() || !tokens.ExpiresAt.After(s.now()) {
		log.Printf("bff: invalid token response has_access=%t has_id=%t type=%q expires_set=%t", tokens.AccessToken != "", tokens.IDToken != "", tokens.TokenType, !tokens.ExpiresAt.IsZero())
		s.revokeTokens(ctx, tokens)
		return out, ErrUnauthenticated
	}
	subject, e := s.provider.ValidateIDToken(ctx, tokens.IDToken, tx.Nonce)
	if e != nil {
		log.Printf("bff: id token failed category=%s", providerErrorCategory(e))
		s.revokeTokens(ctx, tokens)
		return out, mapProviderError(e)
	}
	if !safeIssuer(subject.Issuer) || !safeSubject(subject.Subject) || subject.Issuer != s.cfg.Issuer {
		log.Printf("bff: subject issuer mismatch configured=%q got=%q", s.cfg.Issuer, subject.Issuer)
		s.revokeTokens(ctx, tokens)
		return out, ErrUnauthenticated
	}

	accessToken, refreshToken, organizationID := tokens.AccessToken, tokens.RefreshToken, ""
	if s.cfg.OrganizationScoped {
		if s.cfg.Provisioner == nil || s.orgStore == nil {
			s.revokeTokens(ctx, tokens)
			return out, ErrUnavailable
		}
		orgID, e := s.orgStore.EnsurePersonalOrganization(ctx, subject.Issuer, subject.Subject, func(ctx context.Context) (string, error) {
			return s.cfg.Provisioner.EnsureOrganization(ctx, personalOrganizationName(subject.Issuer, subject.Subject), "Agent CloudDrive personal drive", subject.Subject, ownerRoleName)
		})
		if e != nil || orgID == "" {
			s.revokeTokens(ctx, tokens)
			return out, ErrUnavailable
		}
		if refreshToken == "" {
			log.Printf("bff: organization login missing refresh token")
			s.revokeTokens(ctx, tokens)
			return out, ErrUnauthenticated
		}
		organizationToken, e := s.provider.Refresh(ctx, refreshToken, orgID)
		if e != nil || organizationToken.AccessToken == "" || !strings.EqualFold(organizationToken.TokenType, "Bearer") ||
			organizationToken.ExpiresAt.IsZero() || !organizationToken.ExpiresAt.After(s.now()) {
			log.Printf("bff: organization token failed category=%s", providerErrorCategory(e))
			s.revokeTokens(ctx, tokens)
			return out, ErrUnavailable
		}
		scopes := organizationToken.Scopes
		if scopes == nil {
			scopes = strings.Fields(tokenClaim(organizationToken.AccessToken, "scope"))
		}
		if missing := missingDriveScopes(scopes, s.cfg.Scopes); len(missing) > 0 {
			log.Printf("bff: organization token missing drive scopes count=%d", len(missing))
			// The authorization-code refresh token was already consumed by the
			// organization exchange; revoke the rotated one instead.
			s.revokeTokens(ctx, ports.TokenSet{RefreshToken: organizationToken.RefreshToken, AccessToken: organizationToken.AccessToken})
			return out, ErrOrganizationScope
		}
		accessToken = organizationToken.AccessToken
		if organizationToken.RefreshToken != "" {
			refreshToken = organizationToken.RefreshToken
		}
		tokens.ExpiresAt = organizationToken.ExpiresAt
		organizationID = orgID
	}

	sessionID, e := s.token()
	if e != nil {
		s.revokeTokens(ctx, tokens)
		return out, ErrUnavailable
	}
	sessionHash := sha256.Sum256([]byte(sessionID))
	csrf, e := s.token()
	if e != nil {
		s.revokeTokens(ctx, tokens)
		return out, ErrUnavailable
	}
	csrfHash := sha256.Sum256([]byte(csrf))
	accessEnc, e := s.seal([]byte(accessToken), s.sessionAAD(sessionHash[:]))
	if e != nil {
		s.revokeTokens(ctx, tokens)
		return out, ErrUnavailable
	}
	var refreshEnc []byte
	if refreshToken != "" {
		refreshEnc, e = s.seal([]byte(refreshToken), s.sessionAAD(sessionHash[:]))
		if e != nil {
			s.revokeTokens(ctx, tokens)
			return out, ErrUnavailable
		}
	}
	// The ID token is needed only to build id_token_hint during RP-initiated
	// logout. It is encrypted with the same key and AAD as the other tokens and
	// never leaves the service.
	idTokenEnc, e := s.seal([]byte(tokens.IDToken), s.sessionAAD(sessionHash[:]))
	if e != nil {
		s.revokeTokens(ctx, tokens)
		return out, ErrUnavailable
	}
	expiresAt := s.now().Add(s.cfg.SessionTTL).UTC()
	session := Session{
		Hash:            sessionHash[:],
		Issuer:          subject.Issuer,
		Subject:         subject.Subject,
		OrganizationID:  organizationID,
		AccessTokenEnc:  accessEnc,
		RefreshTokenEnc: refreshEnc,
		IDTokenEnc:      idTokenEnc,
		CSRFHash:        csrfHash[:],
		ExpiresAt:       expiresAt,
		AccessExpiresAt: tokens.ExpiresAt.UTC(),
	}
	if e = s.store.Create(ctx, session); e != nil {
		s.revokeTokens(ctx, tokens)
		return out, ErrUnavailable
	}
	return LoginResult{
		SessionID: sessionID,
		CSRF:      csrf,
		Subject:   subject,
		ExpiresAt: expiresAt,
		MaxAge:    int(s.cfg.SessionTTL / time.Second),
	}, nil
}

func (s *Service) revokeTokens(ctx context.Context, tokens ports.TokenSet) {
	token := tokens.RefreshToken
	if token == "" {
		token = tokens.AccessToken
	}
	if token != "" {
		_ = s.provider.Revoke(ctx, token)
	}
}

// tokenClaim reads non-secret diagnostic claims without validating or logging
// the token itself.
func tokenClaim(raw, name string) string {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	value, _ := claims[name].(string)
	return value
}

func missingDriveScopes(scopes []string, configured []string) []string {
	available := map[string]bool{}
	for _, scope := range scopes {
		available[scope] = true
	}
	missing := []string{}
	for _, scope := range configured {
		if strings.HasPrefix(scope, "drive.") && !available[scope] {
			missing = append(missing, scope)
		}
	}
	return missing
}

func providerErrorCategory(e error) string {
	switch {
	case e == nil:
		return "invalid-token-response"
	case errors.Is(e, ports.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(e, ports.ErrUnavailable):
		return "unavailable"
	case errors.Is(e, ports.ErrIntegrity):
		return "integrity"
	case errors.Is(e, ports.ErrInvalid):
		return "invalid"
	default:
		return "other"
	}
}

func mapProviderError(e error) error {
	if errors.Is(e, ports.ErrUnauthorized) {
		return ErrUnauthenticated
	}
	return ErrUnavailable
}

// Authorize resolves a browser session and returns an access token for the
// fixed /v1 upstream. requireCSRF must be true for non-safe HTTP methods.
func (s *Service) Authorize(ctx context.Context, sessionID, csrf string, requireCSRF bool) (string, error) {
	if sessionID == "" {
		return "", ErrUnauthenticated
	}
	hash := sha256.Sum256([]byte(sessionID))
	session, e := s.store.Get(ctx, hash[:])
	if errors.Is(e, ports.ErrNotFound) {
		return "", ErrUnauthenticated
	}
	if e != nil {
		return "", ErrUnavailable
	}
	if !session.ExpiresAt.After(s.now()) {
		_ = s.store.Delete(ctx, hash[:])
		return "", ErrUnauthenticated
	}
	if s.cfg.OrganizationScoped && session.OrganizationID == "" {
		// Never fall back to a global token once the session is expected to be
		// organization-scoped.
		_ = s.store.Delete(ctx, hash[:])
		return "", ErrUnauthenticated
	}
	if requireCSRF {
		if csrf == "" {
			return "", ErrCSRF
		}
		csrfHash := sha256.Sum256([]byte(csrf))
		if subtle.ConstantTimeCompare(session.CSRFHash, csrfHash[:]) != 1 {
			return "", ErrCSRF
		}
	}
	return s.accessToken(ctx, hash[:], session)
}

func (s *Service) accessToken(ctx context.Context, hash []byte, session Session) (string, error) {
	if len(session.AccessTokenEnc) > 0 && s.now().Add(s.refreshSkew).Before(session.AccessExpiresAt) {
		if plain, e := s.open(session.AccessTokenEnc, s.sessionAAD(hash)); e == nil && len(plain) > 0 {
			return string(plain), nil
		}
	}
	updated, e := s.store.UpdateLocked(ctx, hash, func(current Session) (Session, error) {
		// Another request may have refreshed while this request waited for the
		// row lock. Re-check before spending a refresh token.
		if len(current.AccessTokenEnc) > 0 && s.now().Add(s.refreshSkew).Before(current.AccessExpiresAt) {
			return current, nil
		}
		if len(current.RefreshTokenEnc) == 0 {
			return current, ErrUnauthenticated
		}
		if s.cfg.OrganizationScoped && current.OrganizationID == "" {
			return current, ErrUnauthenticated
		}
		plain, e := s.open(current.RefreshTokenEnc, s.sessionAAD(hash))
		if e != nil || len(plain) == 0 {
			return current, ErrUnauthenticated
		}
		tokens, e := s.provider.Refresh(ctx, string(plain), current.OrganizationID)
		if e != nil || tokens.AccessToken == "" || tokens.ExpiresAt.IsZero() || !tokens.ExpiresAt.After(s.now()) {
			return current, ErrUnauthenticated
		}
		accessEnc, e := s.seal([]byte(tokens.AccessToken), s.sessionAAD(hash))
		if e != nil {
			return current, ErrUnavailable
		}
		refreshEnc := current.RefreshTokenEnc
		if tokens.RefreshToken != "" {
			refreshEnc, e = s.seal([]byte(tokens.RefreshToken), s.sessionAAD(hash))
			if e != nil {
				return current, ErrUnavailable
			}
		}
		idTokenEnc := current.IDTokenEnc
		if tokens.IDToken != "" {
			idTokenEnc, e = s.seal([]byte(tokens.IDToken), s.sessionAAD(hash))
			if e != nil {
				return current, ErrUnavailable
			}
		}
		current.AccessTokenEnc = accessEnc
		current.RefreshTokenEnc = refreshEnc
		current.IDTokenEnc = idTokenEnc
		current.AccessExpiresAt = tokens.ExpiresAt.UTC()
		return current, nil
	})
	if errors.Is(e, ports.ErrNotFound) || errors.Is(e, ErrUnauthenticated) {
		return "", ErrUnauthenticated
	}
	if e != nil {
		return "", ErrUnavailable
	}
	if len(updated.AccessTokenEnc) == 0 {
		return "", ErrUnauthenticated
	}
	plain, e := s.open(updated.AccessTokenEnc, s.sessionAAD(hash))
	if e != nil || len(plain) == 0 {
		return "", ErrUnauthenticated
	}
	return string(plain), nil
}

// Invalidate removes a session without requiring CSRF. It is used only after
// the upstream rejects a token with 401, and by local logout; errors never
// include token material.
func (s *Service) Invalidate(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	hash := sha256.Sum256([]byte(sessionID))
	if e := s.store.Delete(ctx, hash[:]); e != nil {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) Session(ctx context.Context, sessionID string) (SessionInfo, error) {
	var out SessionInfo
	if sessionID == "" {
		return out, ErrUnauthenticated
	}
	hash := sha256.Sum256([]byte(sessionID))
	session, e := s.store.Get(ctx, hash[:])
	if errors.Is(e, ports.ErrNotFound) {
		return out, ErrUnauthenticated
	}
	if e != nil {
		return out, ErrUnavailable
	}
	if !session.ExpiresAt.After(s.now()) {
		_ = s.store.Delete(ctx, hash[:])
		return out, ErrUnauthenticated
	}
	if !safeIssuer(session.Issuer) || !safeSubject(session.Subject) {
		return out, ErrUnauthenticated
	}
	return SessionInfo{Issuer: session.Issuer, Subject: session.Subject, ExpiresAt: session.ExpiresAt.UTC()}, nil
}

// InteractiveProof authenticates a browser-originated confirmation to the
// upstream API without trusting a client-controllable header. The BFF creates
// the proof only after it has verified the session cookie and CSRF token.
func (s *Service) InteractiveProof(method, path string) string {
	ts := strconv.FormatInt(s.now().Unix(), 10)
	return ts + "." + base64.RawURLEncoding.EncodeToString(s.proofMAC(ts, method, path))
}

func (s *Service) proofMAC(ts, method, path string) []byte {
	mac := hmac.New(sha256.New, s.proofKey)
	_, _ = mac.Write([]byte(ts + "\n" + method + "\n" + path))
	return mac.Sum(nil)
}

// VerifyInteractiveProof accepts a proof bound to the exact method and target
// path for a short window. A public client cannot compute it without the BFF
// session key.
func (s *Service) VerifyInteractiveProof(method, path, proof string) bool {
	if proof == "" || len(proof) > 256 {
		return false
	}
	parts := strings.SplitN(proof, ".", 2)
	if len(parts) != 2 {
		return false
	}
	ts, e := strconv.ParseInt(parts[0], 10, 64)
	if e != nil || ts > s.now().Add(30*time.Second).Unix() || ts < s.now().Add(-proofTTL).Unix() {
		return false
	}
	signature, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil || len(signature) != sha256.Size {
		return false
	}
	return hmac.Equal(signature, s.proofMAC(parts[0], method, path))
}

// Logout is the authoritative local logout. It deletes the server-side
// session and then, best-effort, builds the RP-initiated logout URL so the
// browser can end the provider's single sign-on session. A failure to build
// that URL never blocks the local logout; callers still receive the deleted
// session and must treat the user as logged out. Errors and logs never include
// token or URL material.
func (s *Service) Logout(ctx context.Context, sessionID, csrf string) (LogoutResult, error) {
	var out LogoutResult
	if sessionID == "" || csrf == "" {
		return out, ErrUnauthenticated
	}
	hash := sha256.Sum256([]byte(sessionID))
	session, e := s.store.Get(ctx, hash[:])
	if errors.Is(e, ports.ErrNotFound) {
		return out, ErrUnauthenticated
	}
	if e != nil {
		return out, ErrUnavailable
	}
	if !session.ExpiresAt.After(s.now()) {
		_ = s.store.Delete(ctx, hash[:])
		return out, ErrUnauthenticated
	}
	csrfHash := sha256.Sum256([]byte(csrf))
	if subtle.ConstantTimeCompare(session.CSRFHash, csrfHash[:]) != 1 {
		return out, ErrCSRF
	}
	var token string
	if len(session.RefreshTokenEnc) > 0 {
		if plain, e := s.open(session.RefreshTokenEnc, s.sessionAAD(session.Hash)); e == nil {
			token = string(plain)
		}
	}
	if token == "" && len(session.AccessTokenEnc) > 0 {
		if plain, e := s.open(session.AccessTokenEnc, s.sessionAAD(session.Hash)); e == nil {
			token = string(plain)
		}
	}
	if token != "" {
		_ = s.provider.Revoke(ctx, token)
	}
	var idToken string
	if len(session.IDTokenEnc) > 0 {
		if plain, e := s.open(session.IDTokenEnc, s.sessionAAD(session.Hash)); e == nil {
			idToken = string(plain)
		}
	}
	// Deleting the session row is the authoritative logout. If it fails the
	// caller keeps the login state and reports a retryable error; never build
	// a single-sign-on redirect for a session that still exists.
	if e := s.store.Delete(ctx, hash[:]); e != nil {
		return out, ErrUnavailable
	}
	state, e := s.token()
	if e != nil {
		return out, nil
	}
	endCtx, cancel := context.WithTimeout(ctx, endSessionTimeout)
	defer cancel()
	logoutURL, e := s.provider.EndSessionURL(endCtx, logoutHint(idToken, s.now()), s.cfg.PostLogoutRedirectURI, state)
	if e != nil || logoutURL == "" {
		return out, nil
	}
	return LogoutResult{URL: logoutURL, State: state, SSOLogout: true}, nil
}

// logoutHint decides whether an ID token is safe to send as id_token_hint.
// Opaque tokens are passed through for the provider to validate; a token whose
// expiry is known and within the clock skew is omitted so Logto does not reject
// the whole end-session request. Oversized hints would bloat the redirect.
func logoutHint(idToken string, now time.Time) string {
	if idToken == "" || len(idToken) > logoutHintMaxBytes {
		return ""
	}
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return idToken
	}
	payload, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil {
		return idToken
	}
	var claims struct {
		Expires int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return idToken
	}
	if claims.Expires != 0 && claims.Expires <= now.Add(logoutHintSkew).Unix() {
		return ""
	}
	return idToken
}
