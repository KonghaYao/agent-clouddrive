package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultsAndStorage(t *testing.T) {
	t.Setenv("DRIVE_DATABASE_URL", "postgres://example")
	t.Setenv("DRIVE_STORAGE_MODE", "local")
	c, e := Load()
	if e != nil || c.UploadMax != 20<<30 || c.ConvertMax != 100<<20 || c.AllowUnverifiedOCIS {
		t.Fatalf("unsafe config: %+v %v", c, e)
	}
	t.Setenv("DRIVE_STORAGE_MODE", "magic")
	if _, e = Load(); e == nil {
		t.Fatal("invalid storage allowed")
	}
}
func TestSecretFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(p, []byte(" secret\n"), 0600)
	t.Setenv("TEST_SECRET_FILE", p)
	v, e := Secret("TEST_SECRET")
	if e != nil || v != "secret" {
		t.Fatal(v, e)
	}
}

func baseConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DRIVE_DATABASE_URL", "postgres://example")
	t.Setenv("DRIVE_STORAGE_MODE", "local")
	for _, k := range []string{"DRIVE_MASTER_KEYS", "DRIVE_MASTER_KEYS_FILE", "DRIVE_MASTER_KEY_DEFAULT_ID", "DRIVE_MASTER_KEY_ALLOWED_CIDRS", "DRIVE_TRUSTED_PROXY_CIDRS", "DRIVE_DELEGATION_VERIFIED", "DRIVE_DELEGATION_KEY_FILE", "DRIVE_MASTER_KEY_STATUS_URL", "DRIVE_MASTER_KEY_STATUS_TOKEN", "DRIVE_MASTER_KEY_STATUS_TTL_SECONDS", "DRIVE_MASTER_KEY_SCOPES", "DRIVE_MASTER_KEY_INTERACTIVE_CLIENT_ID", "DRIVE_JOB_CREDENTIAL_MODE", "DRIVE_OCIS_SERVICE_TOKEN_URL", "DRIVE_OCIS_SERVICE_CLIENT_ID", "DRIVE_OCIS_SERVICE_CLIENT_SECRET", "DRIVE_OCIS_SERVICE_CLIENT_SECRET_FILE", "DRIVE_OCIS_SERVICE_AUDIENCE", "DRIVE_OCIS_SERVICE_SCOPES", "DRIVE_JOB_CREDENTIAL_TTL_SECONDS", "DRIVE_EXTERNAL_WRITE_ENABLED", "DRIVE_EXTERNAL_WRITE_ISSUERS", "DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET_FILE", "DRIVE_OCIS_WRITE_SERVICE_AUDIENCE", "DRIVE_OCIS_WRITE_SERVICE_SCOPES", "DRIVE_OCIS_WRITE_SERVICE_TTL_SECONDS", "DRIVE_OCIS_WRITE_SERVICE_VERIFIED", "DRIVE_EXTERNAL_SPACE_ISSUERS", "DRIVE_SPACE_PROVISIONER_ENABLED", "DRIVE_SPACE_PROVISIONER_TOKEN_URL", "DRIVE_SPACE_PROVISIONER_CLIENT_ID", "DRIVE_SPACE_PROVISIONER_CLIENT_SECRET", "DRIVE_SPACE_PROVISIONER_CLIENT_SECRET_FILE", "DRIVE_SPACE_PROVISIONER_AUDIENCE", "DRIVE_SPACE_PROVISIONER_SCOPES", "DRIVE_SPACE_PROVISIONER_VERIFIED", "DRIVE_SPACE_PROVISIONER_NATIVE_INSTANCE"} {
		t.Setenv(k, "")
	}
	for _, k := range []string{"DRIVE_AUTH_PROVIDER", "DRIVE_BFF_ENABLED", "DRIVE_BFF_ISSUER", "DRIVE_BFF_PUBLIC_URL", "DRIVE_BFF_CLIENT_ID", "DRIVE_BFF_CLIENT_SECRET", "DRIVE_BFF_CLIENT_SECRET_FILE", "DRIVE_BFF_CREDENTIALS_FILE", "DRIVE_BFF_REDIRECT_URI", "DRIVE_BFF_API_AUDIENCE", "DRIVE_BFF_API_UPSTREAM", "DRIVE_BFF_POST_LOGOUT_REDIRECT_URI", "DRIVE_BFF_SCOPES", "DRIVE_BFF_SESSION_KEY", "DRIVE_BFF_SESSION_KEY_FILE", "DRIVE_BFF_SESSION_TTL_SECONDS", "DRIVE_BFF_TRANSACTION_TTL_SECONDS", "DRIVE_BFF_INSECURE_COOKIE", "DRIVE_LOGTO_MANAGEMENT_URL", "DRIVE_LOGTO_MANAGEMENT_RESOURCE", "DRIVE_LOGTO_MANAGEMENT_CLIENT_ID", "DRIVE_LOGTO_MANAGEMENT_CLIENT_SECRET", "DRIVE_LOGTO_MANAGEMENT_CLIENT_SECRET_FILE", "DRIVE_LOGTO_MANAGEMENT_CREDENTIALS_FILE", "DRIVE_ORIGINAL_STORE", "DRIVE_LOCAL_ORIGINAL_ROOT"} {
		t.Setenv(k, "")
	}
}

func validBFFEnv(t *testing.T) {
	t.Helper()
	baseConfigEnv(t)
	t.Setenv("DRIVE_AUTH_PROVIDER", "logto")
	t.Setenv("DRIVE_BFF_ISSUER", "https://drive.example.com/oidc")
	t.Setenv("DRIVE_BFF_PUBLIC_URL", "https://drive.example.com")
	t.Setenv("DRIVE_BFF_CLIENT_ID", "web-app")
	t.Setenv("DRIVE_BFF_CLIENT_SECRET", "web-secret")
	t.Setenv("DRIVE_BFF_API_AUDIENCE", "https://drive.example.com/v2")
	t.Setenv("DRIVE_BFF_SESSION_KEY", strings.Repeat("k", 32))
	t.Setenv("DRIVE_LOGTO_MANAGEMENT_URL", "http://127.0.0.1:3001")
	t.Setenv("DRIVE_LOGTO_MANAGEMENT_CLIENT_ID", "provisioner")
	t.Setenv("DRIVE_LOGTO_MANAGEMENT_CLIENT_SECRET", "provisioner-secret")
}

func TestBFFDefaultsDisabled(t *testing.T) {
	baseConfigEnv(t)
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if c.BFFEnabled || c.AuthProvider != "keycloak" {
		t.Fatalf("v1 default changed: provider=%q bff=%v", c.AuthProvider, c.BFFEnabled)
	}
	if c.BFFSessionKey != nil || len(c.BFFScopes) != 0 {
		t.Fatal("disabled BFF loaded session material")
	}
}

func TestBFFRequiresCompleteFailClosedConfiguration(t *testing.T) {
	validBFFEnv(t)
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if !c.BFFEnabled || c.AuthProvider != "logto" || c.BFFRedirectURI != "https://drive.example.com/drive/auth/callback" ||
		c.BFFPostLogoutRedirectURI != "https://drive.example.com/drive/" || c.BFFSessionTTL.Seconds() != 28800 ||
		c.BFFTransactionTTL.Seconds() != 600 || len(c.BFFSessionKey) != 32 || c.BFFAPIUpstream != "http://127.0.0.1:8080" ||
		len(c.BFFScopes) != 12 || c.BFFScopes[len(c.BFFScopes)-1] != "drive.feedback" {
		t.Fatalf("valid BFF config not parsed: provider=%q bff=%v redirect=%q session=%v tx=%v", c.AuthProvider, c.BFFEnabled, c.BFFRedirectURI, c.BFFSessionTTL, c.BFFTransactionTTL)
	}
	for _, key := range []string{"DRIVE_BFF_ISSUER", "DRIVE_BFF_CLIENT_ID", "DRIVE_BFF_CLIENT_SECRET", "DRIVE_BFF_API_AUDIENCE", "DRIVE_BFF_SESSION_KEY"} {
		t.Run(key, func(t *testing.T) {
			validBFFEnv(t)
			t.Setenv(key, "")
			if _, e := Load(); e == nil {
				t.Fatalf("missing %s accepted", key)
			}
		})
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_SESSION_KEY", "short")
	if _, e := Load(); e == nil {
		t.Fatal("short session key accepted")
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_REDIRECT_URI", "https://attacker.example/callback")
	if _, e := Load(); e == nil {
		t.Fatal("non-canonical redirect URI accepted")
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_INSECURE_COOKIE", "1")
	if _, e := Load(); e == nil {
		t.Fatal("insecure cookie accepted for https public URL")
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_API_UPSTREAM", "https://public.example.com")
	if _, e := Load(); e == nil {
		t.Fatal("public BFF upstream accepted")
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_LISTEN", "0.0.0.0:9090")
	t.Setenv("DRIVE_BFF_API_UPSTREAM", "")
	c, e = Load()
	if e != nil || c.BFFAPIUpstream != "http://127.0.0.1:9090" {
		t.Fatalf("wildcard listen did not derive loopback upstream: %q %v", c.BFFAPIUpstream, e)
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_API_UPSTREAM", "http://10.1.2.3:8080")
	if _, e := Load(); e != nil {
		t.Fatalf("private IP upstream rejected: %v", e)
	}
}

func TestBFFLocalHTTPRequiresExplicitInsecureCookieOptIn(t *testing.T) {
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_PUBLIC_URL", "http://127.0.0.1:8080")
	t.Setenv("DRIVE_BFF_ISSUER", "http://127.0.0.1:3001/oidc")
	t.Setenv("DRIVE_BFF_API_AUDIENCE", "http://127.0.0.1:8080/v2")
	t.Setenv("DRIVE_BFF_REDIRECT_URI", "")
	if _, e := Load(); e == nil {
		t.Fatal("http BFF URL accepted without insecure cookie opt-in")
	}
	t.Setenv("DRIVE_BFF_INSECURE_COOKIE", "1")
	c, e := Load()
	if e != nil || !c.BFFInsecureCookie || c.BFFRedirectURI != "http://127.0.0.1:8080/drive/auth/callback" {
		t.Fatalf("local insecure BFF config rejected: %+v %v", c.BFFInsecureCookie, e)
	}
}

func TestBFFProviderFlagAndCredentialsFile(t *testing.T) {
	validBFFEnv(t)
	t.Setenv("DRIVE_AUTH_PROVIDER", "")
	t.Setenv("DRIVE_BFF_ENABLED", "1")
	c, e := Load()
	if e != nil || !c.BFFEnabled || c.AuthProvider != "logto" {
		t.Fatalf("BFF_ENABLED did not enable logto: %+v %v", c.AuthProvider, e)
	}
	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_ENABLED", "1")
	t.Setenv("DRIVE_AUTH_PROVIDER", "keycloak")
	if _, e := Load(); e == nil {
		t.Fatal("conflicting provider/flag accepted")
	}

	validBFFEnv(t)
	t.Setenv("DRIVE_BFF_CLIENT_ID", "")
	t.Setenv("DRIVE_BFF_CLIENT_SECRET", "")
	path := filepath.Join(t.TempDir(), "logto-app-secrets.json")
	if e := os.WriteFile(path, []byte(`{"apps":{"web":{"client_id":"from-file","client_secret":"from-file-secret"}}}`), 0o600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("DRIVE_BFF_CREDENTIALS_FILE", path)
	c, e = Load()
	if e != nil || c.BFFClientID != "from-file" || c.BFFClientSecret != "from-file-secret" {
		t.Fatalf("provision credentials file not used: %q %v", c.BFFClientID, e)
	}
}

func TestMasterKeyConfig(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_MASTER_KEYS", `{"k1":"secret1","k2":"secret2"}`)
	t.Setenv("DRIVE_DELEGATION_KEY_FILE", "/run/secrets/delegation_key")
	t.Setenv("DRIVE_MASTER_KEY_DEFAULT_ID", "k1")
	t.Setenv("DRIVE_MASTER_KEY_ALLOWED_CIDRS", "10.0.0.0/8, 127.0.0.1/32")
	t.Setenv("DRIVE_MASTER_KEY_STATUS_URL", "http://fenix-agent:3000/internal/drive/users/")
	t.Setenv("DRIVE_MASTER_KEY_STATUS_TTL_SECONDS", "30")
	t.Setenv("DRIVE_MASTER_KEY_SCOPES", "drive.read,drive.feedback")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if len(c.MasterKeys) != 2 || c.MasterKeys["k2"] != "secret2" || c.MasterKeyDefaultID != "k1" {
		t.Fatalf("keys not parsed: %+v", c.MasterKeys)
	}
	if c.MasterKeyIssuer != "fenix" || c.MasterKeyInteractiveClientID != c.WebClientID {
		t.Fatalf("defaults: %+v", c)
	}
	if len(c.MasterKeyAllowedCIDRs) != 2 || c.MasterKeyAllowedCIDRs[1] != "127.0.0.1/32" {
		t.Fatalf("cidrs: %+v", c.MasterKeyAllowedCIDRs)
	}
	if c.MasterKeyStatusURL != "http://fenix-agent:3000/internal/drive/users" || c.MasterKeyStatusTTL.Seconds() != 30 {
		t.Fatalf("status config: %q %v", c.MasterKeyStatusURL, c.MasterKeyStatusTTL)
	}
	if len(c.MasterKeyScopes) != 2 || c.MasterKeyScopes[1] != "drive.feedback" {
		t.Fatalf("scopes: %+v", c.MasterKeyScopes)
	}
}

func TestMasterKeyDefaults(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_MASTER_KEYS", `{"k1":"secret1"}`)
	t.Setenv("DRIVE_DELEGATION_KEY_FILE", "/run/secrets/delegation_key")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if c.MasterKeyStatusTTL.Seconds() != 60 || len(c.MasterKeyScopes) != 7 || c.MasterKeyScopes[0] != "drive.read" || c.MasterKeyScopes[6] != "drive.feedback" {
		t.Fatalf("master key defaults: %+v", c)
	}
	if len(c.MasterKeyAllowedCIDRs) != 0 {
		t.Fatalf("empty CIDR allowlist must deny every master key request: %+v", c.MasterKeyAllowedCIDRs)
	}
	if c.JobCredentialMode != "auto" || c.OCISServiceAudience != "ocis" || len(c.OCISServiceScopes) != 1 || c.OCISServiceScopes[0] != "drive.read" || c.JobCredentialTTL.Seconds() != 300 {
		t.Fatalf("job credential defaults: %+v", c)
	}
	if c.ExternalWriteEnabled || len(c.ExternalWriteIssuers) != 1 || c.ExternalWriteIssuers[0] != "fenix" || c.OCISWriteServiceTokenURL != "" || c.OCISWriteServiceAudience != "ocis" || len(c.OCISWriteServiceScopes) != 2 || c.OCISWriteServiceScopes[0] != "drive.read" || c.OCISWriteServiceScopes[1] != "drive.write" || c.OCISWriteServiceTTL.Seconds() != 300 || c.OCISWriteServiceVerified {
		t.Fatalf("external write defaults: %+v", c)
	}
	if len(c.ExternalSpaceIssuers) != 1 || c.ExternalSpaceIssuers[0] != "fenix" || c.SpaceProvisionerEnabled || c.SpaceProvisionerTokenURL != "" || c.SpaceProvisionerAudience != "ocis" || len(c.SpaceProvisionerScopes) != 1 || c.SpaceProvisionerScopes[0] != "openid" || c.SpaceProvisionerVerified || c.SpaceProvisionerNativeInstance != "ocis" {
		t.Fatalf("space provisioner defaults: %+v", c)
	}
}

func TestExternalWriteConfig(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_EXTERNAL_WRITE_ENABLED", "true")
	t.Setenv("DRIVE_DELEGATION_KEY_FILE", "/run/secrets/delegation_key")
	t.Setenv("DRIVE_EXTERNAL_WRITE_ISSUERS", "fenix,partner")
	t.Setenv("DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL", "https://ocis.test/token")
	t.Setenv("DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID", "write-client")
	t.Setenv("DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET", "write-secret")
	t.Setenv("DRIVE_OCIS_WRITE_SERVICE_SCOPES", "drive.read drive.write")
	t.Setenv("DRIVE_OCIS_WRITE_SERVICE_TTL_SECONDS", "120")
	t.Setenv("DRIVE_OCIS_WRITE_SERVICE_VERIFIED", "true")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if !c.ExternalWriteEnabled || len(c.ExternalWriteIssuers) != 2 || c.ExternalWriteIssuers[1] != "partner" {
		t.Fatalf("external write enablement: %+v", c)
	}
	if len(c.OCISWriteServiceScopes) != 2 || c.OCISWriteServiceScopes[0] != "drive.read" || c.OCISWriteServiceScopes[1] != "drive.write" || c.OCISWriteServiceTTL.Seconds() != 120 || !c.OCISWriteServiceVerified {
		t.Fatalf("write service config: %+v", c)
	}
}

func TestExternalWriteConfigRejectsUnsafeValues(t *testing.T) {
	full := map[string]string{
		"DRIVE_EXTERNAL_WRITE_ENABLED":           "true",
		"DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL":     "https://ocis.test/token",
		"DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID":     "write-client",
		"DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET": "write-secret",
		"DRIVE_OCIS_WRITE_SERVICE_VERIFIED":      "true",
	}
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"enabled without service", map[string]string{"DRIVE_EXTERNAL_WRITE_ENABLED": "true"}},
		{"enabled without verification", map[string]string{"DRIVE_EXTERNAL_WRITE_ENABLED": "true", "DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL": "https://ocis.test/token", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID": "write-client", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET": "write-secret"}},
		{"enabled without issuers", map[string]string{"DRIVE_EXTERNAL_WRITE_ENABLED": "true", "DRIVE_EXTERNAL_WRITE_ISSUERS": " ", "DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL": "https://ocis.test/token", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID": "write-client", "DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET": "write-secret", "DRIVE_OCIS_WRITE_SERVICE_VERIFIED": "true"}},
		{"partial service", map[string]string{"DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL": "https://ocis.test/token"}},
		{"missing write scope", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_OCIS_WRITE_SERVICE_SCOPES"] = "drive.read"
			return m
		}()},
		{"unknown write scope", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_OCIS_WRITE_SERVICE_SCOPES"] = "drive.read,drive.write,drive.delete"
			return m
		}()},
		{"invalid token url", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL"] = "file:///etc/passwd"
			return m
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseConfigEnv(t)
			t.Setenv("DRIVE_DELEGATION_KEY_FILE", "/run/secrets/delegation_key")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, e := Load(); e == nil {
				t.Fatal("unsafe external write configuration accepted")
			}
		})
	}
}

func TestSpaceProvisionerConfig(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_SPACE_PROVISIONER_ENABLED", "true")
	t.Setenv("DRIVE_EXTERNAL_SPACE_ISSUERS", "fenix,partner")
	t.Setenv("DRIVE_SPACE_PROVISIONER_TOKEN_URL", "https://identity.test/token")
	t.Setenv("DRIVE_SPACE_PROVISIONER_CLIENT_ID", "provisioner-client")
	t.Setenv("DRIVE_SPACE_PROVISIONER_CLIENT_SECRET", "provisioner-secret")
	t.Setenv("DRIVE_SPACE_PROVISIONER_SCOPES", "openid")
	t.Setenv("DRIVE_SPACE_PROVISIONER_VERIFIED", "true")
	t.Setenv("DRIVE_SPACE_PROVISIONER_NATIVE_INSTANCE", "ocis")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if !c.SpaceProvisionerEnabled || !c.SpaceProvisionerVerified || c.SpaceProvisionerNativeInstance != "ocis" {
		t.Fatalf("space provisioner enablement: %+v", c)
	}
	if len(c.ExternalSpaceIssuers) != 2 || c.ExternalSpaceIssuers[1] != "partner" || len(c.SpaceProvisionerScopes) != 1 || c.SpaceProvisionerScopes[0] != "openid" {
		t.Fatalf("space provisioner lists: %+v", c)
	}
}

func TestSpaceProvisionerConfigRejectsUnsafeValues(t *testing.T) {
	full := map[string]string{
		"DRIVE_SPACE_PROVISIONER_ENABLED":       "true",
		"DRIVE_SPACE_PROVISIONER_TOKEN_URL":     "https://identity.test/token",
		"DRIVE_SPACE_PROVISIONER_CLIENT_ID":     "provisioner-client",
		"DRIVE_SPACE_PROVISIONER_CLIENT_SECRET": "provisioner-secret",
		"DRIVE_SPACE_PROVISIONER_VERIFIED":      "true",
	}
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"enabled without client", map[string]string{"DRIVE_SPACE_PROVISIONER_ENABLED": "true"}},
		{"enabled without verification", map[string]string{"DRIVE_SPACE_PROVISIONER_ENABLED": "true", "DRIVE_SPACE_PROVISIONER_TOKEN_URL": "https://identity.test/token", "DRIVE_SPACE_PROVISIONER_CLIENT_ID": "provisioner-client", "DRIVE_SPACE_PROVISIONER_CLIENT_SECRET": "provisioner-secret"}},
		{"enabled without issuers", map[string]string{"DRIVE_SPACE_PROVISIONER_ENABLED": "true", "DRIVE_EXTERNAL_SPACE_ISSUERS": " ", "DRIVE_SPACE_PROVISIONER_TOKEN_URL": "https://identity.test/token", "DRIVE_SPACE_PROVISIONER_CLIENT_ID": "provisioner-client", "DRIVE_SPACE_PROVISIONER_CLIENT_SECRET": "provisioner-secret", "DRIVE_SPACE_PROVISIONER_VERIFIED": "true"}},
		{"partial client", map[string]string{"DRIVE_SPACE_PROVISIONER_TOKEN_URL": "https://identity.test/token"}},
		{"invalid token url", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_SPACE_PROVISIONER_TOKEN_URL"] = "file:///etc/passwd"
			return m
		}()},
		{"non-openid scope", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_SPACE_PROVISIONER_SCOPES"] = "openid,drive.read"
			return m
		}()},
		{"empty scopes", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_SPACE_PROVISIONER_SCOPES"] = " "
			return m
		}()},
		{"blank instance", func() map[string]string {
			m := cloneEnv(full)
			m["DRIVE_SPACE_PROVISIONER_NATIVE_INSTANCE"] = " "
			return m
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, e := Load(); e == nil {
				t.Fatal("unsafe space provisioner configuration accepted")
			}
		})
	}
}

func cloneEnv(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

func TestMasterKeysFileWins(t *testing.T) {
	baseConfigEnv(t)
	p := filepath.Join(t.TempDir(), "master-keys")
	if e := os.WriteFile(p, []byte(`{"file-key":"file-secret"}`), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("DRIVE_MASTER_KEYS", `{"env-key":"env-secret"}`)
	t.Setenv("DRIVE_MASTER_KEYS_FILE", p)
	t.Setenv("DRIVE_DELEGATION_KEY_FILE", "/run/secrets/delegation_key")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if len(c.MasterKeys) != 1 || c.MasterKeys["file-key"] != "file-secret" {
		t.Fatalf("file must take precedence: %+v", c.MasterKeys)
	}
}

func TestMasterKeyConfigRejectsUnsafeValues(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"invalid json", map[string]string{"DRIVE_MASTER_KEYS": `{"k1":`}},
		{"empty secret", map[string]string{"DRIVE_MASTER_KEYS": `{"k1":""}`}},
		{"unsafe key id", map[string]string{"DRIVE_MASTER_KEYS": `{"k1\ninjected":"s"}`}},
		{"invalid cidr", map[string]string{"DRIVE_MASTER_KEYS": `{"k1":"s"}`, "DRIVE_MASTER_KEY_ALLOWED_CIDRS": "not-a-cidr"}},
		{"unknown default", map[string]string{"DRIVE_MASTER_KEYS": `{"k1":"s"}`, "DRIVE_MASTER_KEY_DEFAULT_ID": "k2"}},
		{"invalid status url", map[string]string{"DRIVE_MASTER_KEYS": `{"k1":"s"}`, "DRIVE_MASTER_KEY_STATUS_URL": "file:///etc/passwd"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseConfigEnv(t)
			t.Setenv("DRIVE_DELEGATION_KEY_FILE", "/run/secrets/delegation_key")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, e := Load(); e == nil {
				t.Fatal("unsafe master key configuration accepted")
			}
		})
	}
}

func TestOCISServiceScopesAllowOpenIDForUserInfo(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_OCIS_SERVICE_TOKEN_URL", "http://ocis.test/token")
	t.Setenv("DRIVE_OCIS_SERVICE_CLIENT_ID", "id")
	t.Setenv("DRIVE_OCIS_SERVICE_CLIENT_SECRET", "secret")
	t.Setenv("DRIVE_OCIS_SERVICE_SCOPES", "openid,drive.read")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if len(c.OCISServiceScopes) != 2 || c.OCISServiceScopes[0] != "openid" || c.OCISServiceScopes[1] != "drive.read" {
		t.Fatalf("read service scopes wrong: %v", c.OCISServiceScopes)
	}
}

func TestJobCredentialConfigRejectsUnsafeValues(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"unknown mode", map[string]string{"DRIVE_JOB_CREDENTIAL_MODE": "magic"}},
		{"partial service", map[string]string{"DRIVE_OCIS_SERVICE_TOKEN_URL": "http://ocis.test/token"}},
		{"write scope", map[string]string{"DRIVE_OCIS_SERVICE_TOKEN_URL": "http://ocis.test/token", "DRIVE_OCIS_SERVICE_CLIENT_ID": "id", "DRIVE_OCIS_SERVICE_CLIENT_SECRET": "secret", "DRIVE_OCIS_SERVICE_SCOPES": "drive.read,drive.write"}},
		{"openid without read", map[string]string{"DRIVE_OCIS_SERVICE_TOKEN_URL": "http://ocis.test/token", "DRIVE_OCIS_SERVICE_CLIENT_ID": "id", "DRIVE_OCIS_SERVICE_CLIENT_SECRET": "secret", "DRIVE_OCIS_SERVICE_SCOPES": "openid"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if _, e := Load(); e == nil {
				t.Fatal("unsafe job credential configuration accepted")
			}
		})
	}
}

func TestTrustedProxyConfig(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_TRUSTED_PROXY_CIDRS", "10.0.0.0/8, 192.168.0.0/16")
	t.Setenv("DRIVE_DELEGATION_VERIFIED", "true")
	c, e := Load()
	if e != nil {
		t.Fatal(e)
	}
	if len(c.TrustedProxyCIDRs) != 2 || c.TrustedProxyCIDRs[1] != "192.168.0.0/16" || !c.DelegationVerified {
		t.Fatalf("trusted proxy config: %+v", c)
	}
}

func TestTrustedProxyConfigRejectsInvalidCIDR(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_TRUSTED_PROXY_CIDRS", "not-a-cidr")
	if _, e := Load(); e == nil {
		t.Fatal("invalid trusted proxy CIDR allowed")
	}
}

func TestExternalIdentitiesRequireDelegationKeyFile(t *testing.T) {
	t.Run("master keys", func(t *testing.T) {
		baseConfigEnv(t)
		t.Setenv("DRIVE_MASTER_KEYS", `{"k1":"secret1"}`)
		if _, e := Load(); e == nil {
			t.Fatal("master keys without DRIVE_DELEGATION_KEY_FILE accepted")
		}
	})
	t.Run("external write", func(t *testing.T) {
		baseConfigEnv(t)
		t.Setenv("DRIVE_EXTERNAL_WRITE_ENABLED", "true")
		t.Setenv("DRIVE_EXTERNAL_WRITE_ISSUERS", "fenix")
		t.Setenv("DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL", "https://ocis.test/token")
		t.Setenv("DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID", "write-client")
		t.Setenv("DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET", "write-secret")
		t.Setenv("DRIVE_OCIS_WRITE_SERVICE_VERIFIED", "true")
		if _, e := Load(); e == nil {
			t.Fatal("external write without DRIVE_DELEGATION_KEY_FILE accepted")
		}
	})
}

func TestLoadServiceDoesNotRequireBFFSettings(t *testing.T) {
	baseConfigEnv(t)
	t.Setenv("DRIVE_AUTH_PROVIDER", "logto")
	t.Setenv("DRIVE_BFF_ISSUER", "https://drive.example.com/oidc")
	t.Setenv("DRIVE_BFF_API_AUDIENCE", "https://drive.example.com/v2")
	c, e := LoadService()
	if e != nil {
		t.Fatalf("worker/maintenance config failed on missing BFF-only settings: %v", e)
	}
	if c.BFFEnabled || c.BFFClientID != "" || len(c.BFFSessionKey) != 0 {
		t.Fatalf("LoadService initialized BFF state: %+v", c.BFFEnabled)
	}
	if c.BFFIssuer != "https://drive.example.com/oidc" || c.BFFAudience != "https://drive.example.com/v2" {
		t.Fatalf("v2 API identity inputs missing: %q %q", c.BFFIssuer, c.BFFAudience)
	}
}
