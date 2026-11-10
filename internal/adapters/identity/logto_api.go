package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// LogtoAPI validates organization-scoped Drive API JWTs. It deliberately has
// no OAuth client credentials: token issuance stays in the BFF, while the API
// only verifies signatures and claims.
type LogtoAPI struct {
	*Logto
	localCredential bool
}

func NewLogtoAPI(cfg LogtoConfig) (*LogtoAPI, error) {
	if !validURL(cfg.Issuer) || !validURL(cfg.Audience) {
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
	return &LogtoAPI{Logto: &Logto{cfg: cfg, client: client}, localCredential: cfg.LocalCredential}, nil
}

func (l *LogtoAPI) SubjectStatus(_ context.Context, issuer, subject string) (ports.SubjectStatus, error) {
	if issuer != l.cfg.Issuer || !safeSubject(subject) {
		return ports.SubjectStatus{}, ports.ErrUnauthorized
	}
	// The caller already verified a short-lived Logto JWT. Account suspension
	// takes effect on the next token issuance or session refresh.
	return ports.SubjectStatus{Enabled: true, NativeUserID: subject}, nil
}

func (l *LogtoAPI) Groups(context.Context, string, string) ([]string, error) {
	return nil, nil
}

// DelegatedCredential is intentionally fail closed outside the loopback
// preview stack. A production v2 storage backend must be integrated with its
// own narrowly scoped service credential.
func (l *LogtoAPI) DelegatedCredential(_ context.Context, in ports.DelegationRequest) (ports.Credential, error) {
	if !l.localCredential {
		return ports.Credential{}, ports.ErrUnverified
	}
	sum := sha256.Sum256([]byte(in.Subject.Issuer + "\x00" + in.Subject.Subject))
	return ports.Credential{AccessToken: "local-" + hex.EncodeToString(sum[:])[:24], ExpiresAt: time.Now().Add(time.Hour).UTC()}, nil
}

var _ ports.IdentityAdapter = (*LogtoAPI)(nil)
