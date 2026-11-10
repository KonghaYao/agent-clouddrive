package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// Management is a minimal Logto v1.46.0 Management API client used only for
// first-login personal organization provisioning. Tokens and secrets never
// appear in errors or logs.
type Management struct {
	cfg    ManagementConfig
	client *http.Client

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time
	roleID      string
}

type ManagementConfig struct {
	URL, Resource, ClientID, ClientSecret string
	Client                                *http.Client
	Now                                   func() time.Time
}

func NewManagement(cfg ManagementConfig) (*Management, error) {
	if !validURL(cfg.URL) || cfg.Resource == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, ports.ErrInvalid
	}
	if strings.ContainsAny(cfg.Resource, "\x00\r\n\t ") {
		return nil, ports.ErrInvalid
	}
	client := &http.Client{Timeout: 15 * time.Second}
	if cfg.Client != nil {
		*client = *cfg.Client
		if client.Timeout == 0 {
			client.Timeout = 15 * time.Second
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Management{cfg: cfg, client: client}, nil
}

func (m *Management) bearer(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token != "" && m.cfg.Now().Before(m.tokenExpiry.Add(-30*time.Second)) {
		return m.token, nil
	}
	form := url.Values{
		"grant_type": {"client_credentials"},
		"resource":   {m.cfg.Resource},
		"scope":      {"all"},
	}
	request, e := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(m.cfg.URL, "/")+"/oidc/token", strings.NewReader(form.Encode()))
	if e != nil {
		return "", ports.ErrInvalid
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(m.cfg.ClientID, m.cfg.ClientSecret)
	response, e := m.client.Do(request)
	if e != nil {
		return "", ports.ErrUnavailable
	}
	defer response.Body.Close()
	body, e := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
	if e != nil || len(body) > 2<<20 {
		return "", ports.ErrUnavailable
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return "", ports.ErrUnauthorized
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", ports.ErrUnavailable
	}
	var token struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &token) != nil || token.AccessToken == "" || token.ExpiresIn <= 0 {
		return "", ports.ErrIntegrity
	}
	m.token = token.AccessToken
	m.tokenExpiry = m.cfg.Now().Add(time.Duration(token.ExpiresIn) * time.Second).UTC()
	return m.token, nil
}

type managementError struct {
	status int
	code   string
}

func (e *managementError) Error() string {
	if e.code != "" {
		return "logto management: " + e.code
	}
	return "logto management request failed"
}

func (m *Management) call(ctx context.Context, method, path string, body, out any) error {
	token, e := m.bearer(ctx)
	if e != nil {
		return e
	}
	var reader io.Reader
	if body != nil {
		raw, e := json.Marshal(body)
		if e != nil {
			return ports.ErrInvalid
		}
		reader = bytes.NewReader(raw)
	}
	request, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(m.cfg.URL, "/")+path, reader)
	if e != nil {
		return ports.ErrInvalid
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, e := m.client.Do(request)
	if e != nil {
		return ports.ErrUnavailable
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
	if e != nil || len(raw) > 2<<20 {
		return ports.ErrUnavailable
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &detail)
		code := detail.Code
		if code == "" {
			code = detail.Message
		}
		if len(code) > 200 {
			code = code[:200]
		}
		return &managementError{status: response.StatusCode, code: code}
	}
	if out != nil && len(raw) > 0 {
		if json.Unmarshal(raw, out) != nil {
			return ports.ErrIntegrity
		}
	}
	return nil
}

func managementFailure(e error) error {
	var me *managementError
	if !errors.As(e, &me) {
		return e
	}
	switch me.status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ports.ErrUnauthorized
	case http.StatusNotFound:
		return ports.ErrNotFound
	}
	if me.status >= 500 {
		return ports.ErrUnavailable
	}
	return ports.ErrIntegrity
}

type organization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// EnsureOrganization is idempotent for a deterministic name. It creates the
// organization if missing, then adds the user and role. Existing memberships
// and role assignments are left in place.
func (m *Management) EnsureOrganization(ctx context.Context, name, description, userID, roleName string) (string, error) {
	if name == "" || len(name) > 128 || description == "" || len(description) > 512 ||
		userID == "" || len(userID) > 256 || !safeSubject(userID) ||
		roleName == "" || len(roleName) > 128 || strings.ContainsAny(name+description+roleName, "\x00\r\n") {
		return "", ports.ErrInvalid
	}
	org, e := m.findOrganization(ctx, name)
	if e != nil {
		return "", e
	}
	if org == nil {
		var created organization
		if e = m.call(ctx, http.MethodPost, "/api/organizations", map[string]any{"name": name, "description": description}, &created); e != nil {
			return "", managementFailure(e)
		}
		if created.ID == "" {
			return "", ports.ErrIntegrity
		}
		org = &created
	}
	if e = m.call(ctx, http.MethodPost, "/api/organizations/"+url.PathEscape(org.ID)+"/users", map[string]any{"userIds": []string{userID}}, nil); e != nil {
		return "", managementFailure(e)
	}
	roleID, e := m.ownerRole(ctx, roleName)
	if e != nil {
		return "", e
	}
	if e = m.call(ctx, http.MethodPost, "/api/organizations/"+url.PathEscape(org.ID)+"/users/"+url.PathEscape(userID)+"/roles", map[string]any{"organizationRoleIds": []string{roleID}}, nil); e != nil {
		return "", managementFailure(e)
	}
	return org.ID, nil
}

func (m *Management) findOrganization(ctx context.Context, name string) (*organization, error) {
	var page []organization
	path := "/api/organizations?page=1&page_size=20&q=" + url.QueryEscape(name)
	if e := m.call(ctx, http.MethodGet, path, nil, &page); e != nil {
		return nil, managementFailure(e)
	}
	var found *organization
	for index := range page {
		if page[index].Name != name {
			continue
		}
		if found != nil {
			return nil, ports.ErrIntegrity
		}
		found = &page[index]
	}
	return found, nil
}

func (m *Management) ownerRole(ctx context.Context, name string) (string, error) {
	m.mu.Lock()
	cached := m.roleID
	m.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var roles []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if e := m.call(ctx, http.MethodGet, "/api/organization-roles?page=1&page_size=100", nil, &roles); e != nil {
		return "", managementFailure(e)
	}
	var found string
	for _, role := range roles {
		if role.Name != name {
			continue
		}
		if role.Type != "User" {
			return "", ports.ErrIntegrity
		}
		if found != "" {
			return "", ports.ErrIntegrity
		}
		found = role.ID
	}
	if found == "" {
		return "", ports.ErrNotFound
	}
	m.mu.Lock()
	m.roleID = found
	m.mu.Unlock()
	return found, nil
}
