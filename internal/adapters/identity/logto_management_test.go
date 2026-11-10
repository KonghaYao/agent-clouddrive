package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type managementFixture struct {
	mu          sync.Mutex
	created     bool
	userAdds    int
	roleAdds    int
	tokenCalls  int
	lastPath    string
	lastBearer  string
	basicUser   string
	basicSecret string
}

func newManagementFixture(t *testing.T) (*managementFixture, *Management) {
	t.Helper()
	f := &managementFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.lastPath = r.URL.Path + "?" + r.URL.RawQuery
		f.lastBearer = r.Header.Get("Authorization")
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/oidc/token":
			user, secret, ok := r.BasicAuth()
			if !ok || user != "provisioner" || secret != "client-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.mu.Lock()
			f.tokenCalls++
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "management-token", "expires_in": 3600, "token_type": "Bearer"})
		case r.URL.Path == "/api/organizations" && r.Method == http.MethodGet:
			f.mu.Lock()
			created := f.created
			f.mu.Unlock()
			if created {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "org-1", "name": r.URL.Query().Get("q")}})
			} else {
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		case r.URL.Path == "/api/organizations" && r.Method == http.MethodPost:
			f.mu.Lock()
			f.created = true
			f.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "org-1", "name": "CloudDrive hash"})
		case r.URL.Path == "/api/organizations/org-1/users":
			f.mu.Lock()
			f.userAdds++
			f.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"userIds": []string{"user-1"}})
		case r.URL.Path == "/api/organizations/org-1/users/user-1/roles":
			f.mu.Lock()
			f.roleAdds++
			f.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"organizationRoleIds": []string{"role-1"}})
		case r.URL.Path == "/api/organization-roles":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "role-1", "name": "drive-owner", "type": "User"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	management, e := NewManagement(ManagementConfig{URL: server.URL, Resource: "https://default.logto.app/api", ClientID: "provisioner", ClientSecret: "client-secret", Client: client})
	if e != nil {
		t.Fatal(e)
	}
	return f, management
}

func TestManagementEnsureOrganizationIsIdempotent(t *testing.T) {
	f, management := newManagementFixture(t)
	orgID, e := management.EnsureOrganization(context.Background(), "CloudDrive hash", "personal drive", "user-1", "drive-owner")
	if e != nil || orgID != "org-1" {
		t.Fatalf("provision failed: %q %v", orgID, e)
	}
	if f.tokenCalls != 1 {
		t.Fatalf("management token was not cached: %d", f.tokenCalls)
	}
	if f.userAdds != 1 || f.roleAdds != 1 {
		t.Fatalf("membership/role not assigned: %d/%d", f.userAdds, f.roleAdds)
	}
	if _, e = management.EnsureOrganization(context.Background(), "CloudDrive hash", "personal drive", "user-1", "drive-owner"); e != nil {
		t.Fatal(e)
	}
	if f.tokenCalls != 1 || f.userAdds != 2 || f.roleAdds != 2 {
		t.Fatalf("second run was not idempotent: tokens=%d users=%d roles=%d", f.tokenCalls, f.userAdds, f.roleAdds)
	}
	if strings.Contains(f.lastBearer, "client-secret") {
		t.Fatal("client secret leaked into bearer header")
	}
}

func TestManagementErrorsDoNotContainSecrets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oidc/token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		t.Fatal("unexpected request")
	}))
	defer server.Close()
	management, e := NewManagement(ManagementConfig{URL: server.URL, Resource: "https://default.logto.app/api", ClientID: "provisioner", ClientSecret: "super-secret", Client: server.Client()})
	if e != nil {
		t.Fatal(e)
	}
	_, e = management.EnsureOrganization(context.Background(), "name", "description", "user-1", "drive-owner")
	if e == nil || strings.Contains(e.Error(), "super-secret") {
		t.Fatalf("error leaked secret or was nil: %v", e)
	}
}
