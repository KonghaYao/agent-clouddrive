// Package config loads a fail-closed deployment configuration. No credentials are logged.
package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	DatabaseURL, NATSURL, NATSStream, Listen, MCPListen, PublicURL, MCPURL, OIDCIssuer, Audience, WebClientID, OCISURL, OCISAudience, TrashDir, ArtifactRoot, StorageMode, MeiliURL, MeiliKey, MeiliIndex, AnyDocURL, OCRURL, PreviewURL, NodeID, PipelineVersion, VisionModel, VisionProvider, OCRModelManifest string
	AllowedOrigins                                                                                                                                                                                                                                                                                               []string
	UploadMax, ConvertMax, DefaultQuota                                                                                                                                                                                                                                                                          int64
	ConvertPages                                                                                                                                                                                                                                                                                                 int
	Lease                                                                                                                                                                                                                                                                                                        time.Duration
	AllowUnverifiedOCIS                                                                                                                                                                                                                                                                                          bool
	TusDiagnostic                                                                                                                                                                                                                                                                                                bool

	// MasterKeys authenticates a trusted caller that asserts a subject through
	// X-On-Behalf-Of. Empty means the master-key path is disabled (fail closed).
	MasterKeys                   map[string]string
	MasterKeyDefaultID           string
	MasterKeyIssuer              string
	MasterKeyInteractiveClientID string
	MasterKeyAllowedCIDRs        []string
	TrustedProxyCIDRs            []string
	DelegationVerified           bool
	DelegationKeyFile            string
	MasterKeyStatusURL           string
	MasterKeyStatusToken         string
	MasterKeyStatusTTL           time.Duration
	MasterKeyScopes              []string

	// Background job credentials never authenticate inbound requests.
	JobCredentialMode       string
	OCISServiceTokenURL     string
	OCISServiceClientID     string
	OCISServiceClientSecret string
	OCISServiceAudience     string
	OCISServiceScopes       []string
	JobCredentialTTL        time.Duration

	// Optional Logto Web BFF. Disabled by default; when disabled the v1
	// Keycloak path is unchanged. When enabled all fields below are required
	// and validated fail-closed before the listener starts.
	BFFEnabled               bool
	AuthProvider             string
	BFFIssuer                string
	BFFPublicURL             string
	BFFClientID              string
	BFFClientSecret          string
	BFFRedirectURI           string
	BFFAudience              string
	BFFAPIUpstream           string
	BFFPostLogoutRedirectURI string
	BFFScopes                []string
	BFFSessionKey            []byte
	BFFSessionTTL            time.Duration
	BFFTransactionTTL        time.Duration
	BFFInsecureCookie        bool

	// Logto Management API client used only for first-login personal
	// organization provisioning. Credentials are loaded from a 0600 file or
	// environment and are never logged.
	LogtoManagementURL          string
	LogtoManagementResource     string
	LogtoManagementClientID     string
	LogtoManagementClientSecret string

	// Local original store is a loopback-only preview/test facility. It is
	// never selected for a non-local public origin.
	LocalOriginalStore bool
	LocalOriginalRoot  string

	// S3 original store keeps committed originals in the private RustFS bucket.
	// Only in-flight upload chunks use the local temp directory.
	S3OriginalStore               bool
	S3OriginalEndpoint            string
	S3OriginalRegion              string
	S3OriginalBucket              string
	S3OriginalPrefix              string
	S3OriginalTempDir             string
	S3OriginalForcePathStyle      bool
	S3OriginalMaxUploadChunkBytes int64

	// External write credentials are a separate, independently verified
	// capability. They are never used for background jobs or inbound auth.
	ExternalWriteEnabled         bool
	ExternalWriteIssuers         []string
	OCISWriteServiceTokenURL     string
	OCISWriteServiceClientID     string
	OCISWriteServiceClientSecret string
	OCISWriteServiceAudience     string
	OCISWriteServiceScopes       []string
	OCISWriteServiceTTL          time.Duration
	OCISWriteServiceVerified     bool

	// The space provisioner creates native project spaces for externally
	// asserted identities. It is a separate high-privilege client.
	ExternalSpaceIssuers           []string
	SpaceProvisionerEnabled        bool
	SpaceProvisionerTokenURL       string
	SpaceProvisionerClientID       string
	SpaceProvisionerClientSecret   string
	SpaceProvisionerAudience       string
	SpaceProvisionerScopes         []string
	SpaceProvisionerVerified       bool
	SpaceProvisionerNativeInstance string
}

const (
	// These are the optional drive scopes configured on the interactive web
	// client in deploy/compose/keycloak/clouddrive-realm.template.json.
	defaultDriveScopes           = "drive.read,drive.write,drive.delete,drive.restore,drive.convert,drive.share.request,drive.feedback"
	organizationsScope           = "urn:logto:scope:organizations"
	defaultBFFScopes             = "openid profile email offline_access " + organizationsScope + " " + defaultDriveScopes
	defaultServiceScope          = "drive.read"
	defaultWriteServiceScopes    = "drive.read,drive.write"
	defaultSpaceProvisionerScope = "openid"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func integer(k string, d int64) int64 {
	v, e := strconv.ParseInt(env(k, strconv.FormatInt(d, 10)), 10, 64)
	if e != nil || v < 0 {
		return d
	}
	return v
}
func Secret(name string) (string, error) {
	p := os.Getenv(name + "_FILE")
	if p != "" {
		b, e := os.ReadFile(p)
		return strings.TrimSpace(string(b)), e
	}
	return os.Getenv(name), nil
}
func list(k, d string) []string {
	out := []string{}
	for _, v := range strings.Split(env(k, d), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
func scopeList(k, d string) []string {
	out := []string{}
	for _, v := range strings.FieldsFunc(env(k, d), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	}) {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
func positive(v, d int64) int64 {
	if v <= 0 {
		return d
	}
	return v
}
func httpBaseURL(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func truthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes":
		return true
	}
	return false
}
func loopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
func secureBFFURL(raw string, allowLoopbackHTTP bool) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return allowLoopbackHTTP && u.Scheme == "http" && loopbackHost(u.Hostname())
}
func bffOriginURL(raw string, allowLoopbackHTTP bool) bool {
	u, e := url.Parse(raw)
	return e == nil && (u.Path == "" || u.Path == "/") && secureBFFURL(raw, allowLoopbackHTTP)
}
func privateHTTPOrigin(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

func defaultBFFUpstream(listen string) (string, error) {
	host, port, e := net.SplitHostPort(listen)
	if e != nil || port == "" {
		return "", errors.New("cannot derive DRIVE_BFF_API_UPSTREAM from DRIVE_LISTEN; set it explicitly to a loopback/private origin")
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

func bffSecretBytes() ([]byte, error) {
	if p := os.Getenv("DRIVE_BFF_SESSION_KEY_FILE"); p != "" {
		b, e := os.ReadFile(p)
		if e != nil {
			return nil, e
		}
		b = bytes.TrimRight(b, "\r\n")
		return b, nil
	}
	return []byte(os.Getenv("DRIVE_BFF_SESSION_KEY")), nil
}
func decodeBFFSessionKey(raw []byte) ([]byte, error) {
	if len(raw) == 32 {
		return raw, nil
	}
	text := strings.TrimSpace(string(raw))
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if decoded, e := encoding.DecodeString(text); e == nil && len(decoded) == 32 {
			return decoded, nil
		}
	}
	return nil, errors.New("DRIVE_BFF_SESSION_KEY must be exactly 32 bytes (raw or base64)")
}

type bffCredentialsFile struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Apps         map[string]struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	} `json:"apps"`
}

func localPublicHost(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || loopbackHost(host)
}

// loadManagementCredentials reads the provisioner M2M client. Explicit
// DRIVE_LOGTO_MANAGEMENT_* values win; otherwise the shared credentials file
// written by deploy/v2/provision.py is used (apps.provisioner).
func loadManagementCredentials() (string, string, error) {
	clientID := os.Getenv("DRIVE_LOGTO_MANAGEMENT_CLIENT_ID")
	clientSecret, e := Secret("DRIVE_LOGTO_MANAGEMENT_CLIENT_SECRET")
	if e != nil {
		return "", "", e
	}
	path := os.Getenv("DRIVE_LOGTO_MANAGEMENT_CREDENTIALS_FILE")
	if path == "" {
		path = os.Getenv("DRIVE_BFF_CREDENTIALS_FILE")
	}
	if path != "" && (clientID == "" || clientSecret == "") {
		b, e := os.ReadFile(path)
		if e != nil {
			return "", "", e
		}
		if len(b) > 64<<10 {
			return "", "", errors.New("Logto Management API credentials file is too large")
		}
		var data bffCredentialsFile
		if json.Unmarshal(b, &data) != nil {
			return "", "", errors.New("Logto Management API credentials file must be JSON")
		}
		provisioner := data.Apps["provisioner"]
		if clientID == "" {
			clientID = provisioner.ClientID
		}
		if clientSecret == "" {
			clientSecret = provisioner.ClientSecret
		}
	}
	return clientID, clientSecret, nil
}

func loadBFFCredentials() (string, string, error) {
	clientID := os.Getenv("DRIVE_BFF_CLIENT_ID")
	clientSecret, e := Secret("DRIVE_BFF_CLIENT_SECRET")
	if e != nil {
		return "", "", e
	}
	if p := os.Getenv("DRIVE_BFF_CREDENTIALS_FILE"); p != "" {
		b, e := os.ReadFile(p)
		if e != nil {
			return "", "", e
		}
		if len(b) > 64<<10 {
			return "", "", errors.New("DRIVE_BFF_CREDENTIALS_FILE is too large")
		}
		var data bffCredentialsFile
		if json.Unmarshal(b, &data) != nil {
			return "", "", errors.New("DRIVE_BFF_CREDENTIALS_FILE must be JSON")
		}
		web := data.Apps["web"]
		if clientID == "" {
			clientID = data.ClientID
			if clientID == "" {
				clientID = web.ClientID
			}
		}
		if clientSecret == "" {
			clientSecret = data.ClientSecret
			if clientSecret == "" {
				clientSecret = web.ClientSecret
			}
		}
	}
	return clientID, clientSecret, nil
}
func parseMasterKeys() (map[string]string, error) {
	raw, e := Secret("DRIVE_MASTER_KEYS")
	if e != nil {
		return nil, e
	}
	if raw == "" {
		return nil, nil
	}
	var keys map[string]string
	if json.Unmarshal([]byte(raw), &keys) != nil {
		return nil, errors.New("DRIVE_MASTER_KEYS must be a JSON object of key id to secret")
	}
	for id, secret := range keys {
		if id == "" || len(id) > 128 || strings.ContainsAny(id, "\x00\r\n\t") || secret == "" || len(secret) > 4096 {
			return nil, errors.New("DRIVE_MASTER_KEYS contains an empty, overlong or unsafe entry")
		}
	}
	return keys, nil
}

// Load reads the complete configuration, including the optional browser BFF.
// It is used by the API command only. Worker and maintenance use LoadService,
// which does not require BFF-only settings.
func Load() (Config, error) { return load(true) }

// LoadService reads configuration for non-browser commands. The BFF is never
// initialized by those commands, so missing DRIVE_BFF_* values must not block
// startup.
func LoadService() (Config, error) { return load(false) }

func load(requireBFF bool) (Config, error) {
	c := Config{DatabaseURL: env("DRIVE_DATABASE_URL", ""), NATSURL: env("DRIVE_NATS_URL", "nats://nats:4222"), NATSStream: env("DRIVE_NATS_STREAM", "CLOUDDRIVE"), Listen: env("DRIVE_LISTEN", ":8080"), MCPListen: env("DRIVE_MCP_LISTEN", ":8081"), PublicURL: env("DRIVE_PUBLIC_URL", "http://localhost:8080"), MCPURL: env("DRIVE_MCP_PUBLIC_URL", "http://localhost:8080/mcp"), OIDCIssuer: env("DRIVE_OIDC_ISSUER", ""), Audience: env("DRIVE_OAUTH_AUDIENCE", "agent-clouddrive"), WebClientID: env("DRIVE_WEB_CLIENT_ID", "clouddrive-web"), OCISURL: env("DRIVE_OCIS_INTERNAL_URL", "http://ocis:9200"), OCISAudience: env("DRIVE_OCIS_AUDIENCE", "ocis"), TrashDir: env("DRIVE_TRASH_RESERVED_DIR", ".clouddrive-retained"), ArtifactRoot: env("DRIVE_ARTIFACT_LOCAL_ROOT", "/data/artifacts"), StorageMode: env("DRIVE_STORAGE_MODE", "s3"), MeiliURL: env("DRIVE_MEILI_URL", "http://meilisearch:7700"), MeiliIndex: env("DRIVE_MEILI_INDEX", "clouddrive"), AnyDocURL: env("DRIVE_ANYDOC_URL", "http://anydoc:8090"), OCRURL: env("DRIVE_OCR_URL", "http://paddleocr:8090"), PreviewURL: env("DRIVE_PREVIEW_INTERNAL_URL", "http://preview:8090"), NodeID: env("DRIVE_NODE_ID", "single-node"), AllowedOrigins: strings.Split(env("DRIVE_ALLOWED_ORIGINS", "http://localhost:8080"), ","), UploadMax: integer("DRIVE_UPLOAD_MAX_BYTES", 20<<30), ConvertMax: integer("DRIVE_CONVERT_MAX_BYTES", 100<<20), DefaultQuota: integer("DRIVE_DEFAULT_QUOTA_BYTES", 100<<30), ConvertPages: int(integer("DRIVE_CONVERT_MAX_PAGES", 500)), Lease: time.Duration(integer("DRIVE_JOB_LEASE_SECONDS", 300)) * time.Second, AllowUnverifiedOCIS: os.Getenv("DRIVE_OCIS_INTEGRATION_VERIFIED") == "true"}
	c.PipelineVersion = env("DRIVE_CONVERTER_PIPELINE_VERSION", "clouddrive-converter/1.0.0;anydoc/0.2.4;pypdf/6.10.0;pypdfium2/5.14.0;Pillow/12.3.0;CairoSVG/2.8.2;paddleocr/3.3.2;paddlepaddle/3.2.2")
	c.DelegationVerified = os.Getenv("DRIVE_DELEGATION_VERIFIED") == "true"
	c.DelegationKeyFile = os.Getenv("DRIVE_DELEGATION_KEY_FILE")
	c.VisionModel = env("DRIVE_VISION_MODEL", "")
	c.VisionProvider = env("DRIVE_VISION_PROVIDER_ID", "unconfigured")
	c.OCRModelManifest = env("DRIVE_OCR_MODEL_MANIFEST_SHA256", "e01cdb67ad05659f292bd6cefeadf6c953bbf799ef39e545133738147c59f750")
	var e error
	c.MasterKeys, e = parseMasterKeys()
	if e != nil {
		return c, e
	}
	c.MasterKeyDefaultID = env("DRIVE_MASTER_KEY_DEFAULT_ID", "")
	c.MasterKeyIssuer = env("DRIVE_MASTER_KEY_ISSUER", "fenix")
	c.MasterKeyInteractiveClientID = env("DRIVE_MASTER_KEY_INTERACTIVE_CLIENT_ID", c.WebClientID)
	c.MasterKeyAllowedCIDRs = list("DRIVE_MASTER_KEY_ALLOWED_CIDRS", "")
	c.TrustedProxyCIDRs = list("DRIVE_TRUSTED_PROXY_CIDRS", "")
	c.MasterKeyStatusURL = strings.TrimRight(env("DRIVE_MASTER_KEY_STATUS_URL", ""), "/")
	c.MasterKeyStatusTTL = time.Duration(positive(integer("DRIVE_MASTER_KEY_STATUS_TTL_SECONDS", 60), 60)) * time.Second
	c.MasterKeyScopes = scopeList("DRIVE_MASTER_KEY_SCOPES", defaultDriveScopes)
	if c.MasterKeyDefaultID != "" && len(c.MasterKeys) > 0 {
		if _, ok := c.MasterKeys[c.MasterKeyDefaultID]; !ok {
			return c, errors.New("DRIVE_MASTER_KEY_DEFAULT_ID is not present in DRIVE_MASTER_KEYS")
		}
	}
	for _, cidr := range c.MasterKeyAllowedCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return c, errors.New("DRIVE_MASTER_KEY_ALLOWED_CIDRS contains an invalid CIDR")
		}
	}
	for _, cidr := range c.TrustedProxyCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return c, errors.New("DRIVE_TRUSTED_PROXY_CIDRS contains an invalid CIDR")
		}
	}
	if c.MasterKeyStatusURL != "" && !httpBaseURL(c.MasterKeyStatusURL) {
		return c, errors.New("DRIVE_MASTER_KEY_STATUS_URL must be an http(s) base URL without credentials, query or fragment")
	}
	c.JobCredentialMode = env("DRIVE_JOB_CREDENTIAL_MODE", "auto")
	switch c.JobCredentialMode {
	case "auto", "delegation", "service", "disabled":
	default:
		return c, errors.New("DRIVE_JOB_CREDENTIAL_MODE must be auto, delegation, service or disabled")
	}
	c.OCISServiceTokenURL = strings.TrimRight(env("DRIVE_OCIS_SERVICE_TOKEN_URL", ""), "/")
	c.OCISServiceClientID = env("DRIVE_OCIS_SERVICE_CLIENT_ID", "")
	c.OCISServiceClientSecret, e = Secret("DRIVE_OCIS_SERVICE_CLIENT_SECRET")
	if e != nil {
		return c, e
	}
	c.OCISServiceAudience = env("DRIVE_OCIS_SERVICE_AUDIENCE", "ocis")
	c.OCISServiceScopes = scopeList("DRIVE_OCIS_SERVICE_SCOPES", defaultServiceScope)
	c.JobCredentialTTL = time.Duration(positive(integer("DRIVE_JOB_CREDENTIAL_TTL_SECONDS", 300), 300)) * time.Second
	if c.OCISServiceTokenURL != "" || c.OCISServiceClientID != "" || c.OCISServiceClientSecret != "" {
		if c.OCISServiceTokenURL == "" || c.OCISServiceClientID == "" || c.OCISServiceClientSecret == "" || c.OCISServiceAudience == "" {
			return c, errors.New("DRIVE_OCIS_SERVICE_TOKEN_URL, DRIVE_OCIS_SERVICE_CLIENT_ID and DRIVE_OCIS_SERVICE_CLIENT_SECRET must be configured together")
		}
		if !httpBaseURL(c.OCISServiceTokenURL) {
			return c, errors.New("DRIVE_OCIS_SERVICE_TOKEN_URL must be an http(s) URL without credentials, query or fragment")
		}
		hasRead := false
		for _, scope := range c.OCISServiceScopes {
			if scope != defaultServiceScope && scope != "openid" {
				return c, errors.New("DRIVE_OCIS_SERVICE_SCOPES must be read-only (drive.read, openid)")
			}
			if scope == defaultServiceScope {
				hasRead = true
			}
		}
		if !hasRead {
			return c, errors.New("DRIVE_OCIS_SERVICE_SCOPES must contain drive.read")
		}
	}
	c.ExternalWriteEnabled = os.Getenv("DRIVE_EXTERNAL_WRITE_ENABLED") == "true"
	c.ExternalWriteIssuers = list("DRIVE_EXTERNAL_WRITE_ISSUERS", "fenix")
	c.OCISWriteServiceTokenURL = strings.TrimRight(env("DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL", ""), "/")
	c.OCISWriteServiceClientID = env("DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID", "")
	c.OCISWriteServiceClientSecret, e = Secret("DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET")
	if e != nil {
		return c, e
	}
	c.OCISWriteServiceAudience = env("DRIVE_OCIS_WRITE_SERVICE_AUDIENCE", "ocis")
	c.OCISWriteServiceScopes = scopeList("DRIVE_OCIS_WRITE_SERVICE_SCOPES", defaultWriteServiceScopes)
	c.OCISWriteServiceTTL = time.Duration(positive(integer("DRIVE_OCIS_WRITE_SERVICE_TTL_SECONDS", 300), 300)) * time.Second
	c.OCISWriteServiceVerified = os.Getenv("DRIVE_OCIS_WRITE_SERVICE_VERIFIED") == "true"
	writeConfigured := c.OCISWriteServiceTokenURL != "" || c.OCISWriteServiceClientID != "" || c.OCISWriteServiceClientSecret != ""
	if writeConfigured {
		if c.OCISWriteServiceTokenURL == "" || c.OCISWriteServiceClientID == "" || c.OCISWriteServiceClientSecret == "" || c.OCISWriteServiceAudience == "" {
			return c, errors.New("DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL, DRIVE_OCIS_WRITE_SERVICE_CLIENT_ID and DRIVE_OCIS_WRITE_SERVICE_CLIENT_SECRET must be configured together")
		}
		if !httpBaseURL(c.OCISWriteServiceTokenURL) {
			return c, errors.New("DRIVE_OCIS_WRITE_SERVICE_TOKEN_URL must be an http(s) URL without credentials, query or fragment")
		}
		hasWrite := false
		for _, scope := range c.OCISWriteServiceScopes {
			if scope == "drive.write" {
				hasWrite = true
			}
			if scope != "drive.read" && scope != "drive.write" && scope != "openid" {
				return c, errors.New("DRIVE_OCIS_WRITE_SERVICE_SCOPES may contain only drive.read, drive.write or openid")
			}
		}
		if !hasWrite {
			return c, errors.New("DRIVE_OCIS_WRITE_SERVICE_SCOPES must contain drive.write")
		}
	}
	if c.ExternalWriteEnabled {
		if len(c.ExternalWriteIssuers) == 0 {
			return c, errors.New("DRIVE_EXTERNAL_WRITE_ISSUERS must not be empty when DRIVE_EXTERNAL_WRITE_ENABLED=true")
		}
		if !writeConfigured {
			return c, errors.New("DRIVE_EXTERNAL_WRITE_ENABLED requires a configured write service credential")
		}
		if !c.OCISWriteServiceVerified {
			return c, errors.New("DRIVE_EXTERNAL_WRITE_ENABLED requires DRIVE_OCIS_WRITE_SERVICE_VERIFIED=true")
		}
	}
	c.ExternalSpaceIssuers = list("DRIVE_EXTERNAL_SPACE_ISSUERS", "fenix")
	c.SpaceProvisionerEnabled = os.Getenv("DRIVE_SPACE_PROVISIONER_ENABLED") == "true"
	c.SpaceProvisionerTokenURL = strings.TrimRight(env("DRIVE_SPACE_PROVISIONER_TOKEN_URL", ""), "/")
	c.SpaceProvisionerClientID = env("DRIVE_SPACE_PROVISIONER_CLIENT_ID", "")
	c.SpaceProvisionerClientSecret, e = Secret("DRIVE_SPACE_PROVISIONER_CLIENT_SECRET")
	if e != nil {
		return c, e
	}
	c.SpaceProvisionerAudience = env("DRIVE_SPACE_PROVISIONER_AUDIENCE", "ocis")
	c.SpaceProvisionerScopes = scopeList("DRIVE_SPACE_PROVISIONER_SCOPES", defaultSpaceProvisionerScope)
	c.SpaceProvisionerVerified = os.Getenv("DRIVE_SPACE_PROVISIONER_VERIFIED") == "true"
	c.SpaceProvisionerNativeInstance = strings.TrimSpace(env("DRIVE_SPACE_PROVISIONER_NATIVE_INSTANCE", "ocis"))
	if c.SpaceProvisionerNativeInstance == "" || len(c.SpaceProvisionerNativeInstance) > 128 || strings.ContainsAny(c.SpaceProvisionerNativeInstance, " \t\r\n\x00") {
		return c, errors.New("DRIVE_SPACE_PROVISIONER_NATIVE_INSTANCE must be a non-empty instance name")
	}
	provisionerConfigured := c.SpaceProvisionerTokenURL != "" || c.SpaceProvisionerClientID != "" || c.SpaceProvisionerClientSecret != ""
	if provisionerConfigured {
		if c.SpaceProvisionerTokenURL == "" || c.SpaceProvisionerClientID == "" || c.SpaceProvisionerClientSecret == "" || c.SpaceProvisionerAudience == "" {
			return c, errors.New("DRIVE_SPACE_PROVISIONER_TOKEN_URL, DRIVE_SPACE_PROVISIONER_CLIENT_ID and DRIVE_SPACE_PROVISIONER_CLIENT_SECRET must be configured together")
		}
		if !httpBaseURL(c.SpaceProvisionerTokenURL) {
			return c, errors.New("DRIVE_SPACE_PROVISIONER_TOKEN_URL must be an http(s) URL without credentials, query or fragment")
		}
		if len(c.SpaceProvisionerScopes) == 0 {
			return c, errors.New("DRIVE_SPACE_PROVISIONER_SCOPES must be openid")
		}
		for _, scope := range c.SpaceProvisionerScopes {
			if scope != defaultSpaceProvisionerScope {
				return c, errors.New("DRIVE_SPACE_PROVISIONER_SCOPES must be openid")
			}
		}
	}
	if c.SpaceProvisionerEnabled {
		if len(c.ExternalSpaceIssuers) == 0 {
			return c, errors.New("DRIVE_EXTERNAL_SPACE_ISSUERS must not be empty when DRIVE_SPACE_PROVISIONER_ENABLED=true")
		}
		if !provisionerConfigured {
			return c, errors.New("DRIVE_SPACE_PROVISIONER_ENABLED requires a configured provisioner client")
		}
		if !c.SpaceProvisionerVerified {
			return c, errors.New("DRIVE_SPACE_PROVISIONER_ENABLED requires DRIVE_SPACE_PROVISIONER_VERIFIED=true")
		}
	}
	if c.MasterKeyStatusToken, e = Secret("DRIVE_MASTER_KEY_STATUS_TOKEN"); e != nil {
		return c, e
	}
	// Diagnostic tus logging is metadata only (upload id, method, status, code) and off by default.
	c.TusDiagnostic = os.Getenv("DRIVE_TUS_DIAGNOSTIC") == "1"
	c.MeiliKey, e = Secret("DRIVE_MEILI_API_KEY")
	if e != nil {
		return c, e
	}
	provider := env("DRIVE_AUTH_PROVIDER", "keycloak")
	bffFlag := truthy("DRIVE_BFF_ENABLED")
	if provider != "keycloak" && provider != "logto" {
		return c, errors.New("DRIVE_AUTH_PROVIDER must be keycloak or logto")
	}
	if bffFlag {
		if os.Getenv("DRIVE_AUTH_PROVIDER") != "" && provider != "logto" {
			return c, errors.New("DRIVE_BFF_ENABLED=1 requires DRIVE_AUTH_PROVIDER=logto")
		}
		provider = "logto"
	}
	c.AuthProvider = provider
	c.BFFEnabled = requireBFF && (bffFlag || provider == "logto")
	if !requireBFF {
		c.BFFEnabled = false
	}
	allowHTTP := truthy("DRIVE_BFF_INSECURE_COOKIE")
	if provider == "logto" {
		// The v2 API identity needs the issuer and audience in every command,
		// including the worker. The remaining BFF-only values are validated
		// below and required only by the API process.
		c.BFFInsecureCookie = allowHTTP
		c.BFFIssuer = strings.TrimRight(env("DRIVE_BFF_ISSUER", ""), "/")
		c.BFFPublicURL = strings.TrimRight(env("DRIVE_BFF_PUBLIC_URL", c.PublicURL), "/")
		c.BFFAudience = env("DRIVE_BFF_API_AUDIENCE", "")
		if !requireBFF {
			if c.BFFIssuer != "" && !secureBFFURL(c.BFFIssuer, allowHTTP) {
				return c, errors.New("DRIVE_BFF_ISSUER must be an https URL (http is allowed only for loopback tests with DRIVE_BFF_INSECURE_COOKIE=1)")
			}
			if c.BFFAudience != "" && !secureBFFURL(c.BFFAudience, allowHTTP) {
				return c, errors.New("DRIVE_BFF_API_AUDIENCE must be an absolute https URL")
			}
		}
	}
	if c.BFFEnabled {
		if !secureBFFURL(c.BFFIssuer, allowHTTP) {
			return c, errors.New("DRIVE_BFF_ISSUER must be an https URL (http is allowed only for loopback tests with DRIVE_BFF_INSECURE_COOKIE=1)")
		}
		if !bffOriginURL(c.BFFPublicURL, allowHTTP) {
			return c, errors.New("DRIVE_BFF_PUBLIC_URL must be an https origin without credentials, query or fragment")
		}
		if c.BFFInsecureCookie {
			u, _ := url.Parse(c.BFFPublicURL)
			if u.Scheme != "http" || !loopbackHost(u.Hostname()) {
				return c, errors.New("DRIVE_BFF_INSECURE_COOKIE is allowed only for a loopback http public URL")
			}
		}
		expectedRedirect := c.BFFPublicURL + "/drive/auth/callback"
		c.BFFRedirectURI = env("DRIVE_BFF_REDIRECT_URI", expectedRedirect)
		if c.BFFRedirectURI != expectedRedirect || !secureBFFURL(c.BFFRedirectURI, allowHTTP) {
			return c, errors.New("DRIVE_BFF_REDIRECT_URI must equal <DRIVE_BFF_PUBLIC_URL>/drive/auth/callback")
		}
		c.BFFAudience = env("DRIVE_BFF_API_AUDIENCE", "")
		if c.BFFAudience == "" || !secureBFFURL(c.BFFAudience, allowHTTP) {
			return c, errors.New("DRIVE_BFF_API_AUDIENCE must be an absolute https URL")
		}
		c.BFFAPIUpstream = strings.TrimRight(env("DRIVE_BFF_API_UPSTREAM", ""), "/")
		if c.BFFAPIUpstream == "" {
			derived, e := defaultBFFUpstream(c.Listen)
			if e != nil {
				return c, e
			}
			c.BFFAPIUpstream = derived
		}
		if !privateHTTPOrigin(c.BFFAPIUpstream) {
			return c, errors.New("DRIVE_BFF_API_UPSTREAM must be a loopback or private-network http(s) origin without path or credentials")
		}
		c.BFFPostLogoutRedirectURI = env("DRIVE_BFF_POST_LOGOUT_REDIRECT_URI", c.BFFPublicURL+"/drive/")
		if !secureBFFURL(c.BFFPostLogoutRedirectURI, allowHTTP) {
			return c, errors.New("DRIVE_BFF_POST_LOGOUT_REDIRECT_URI must be an absolute https URL")
		}
		c.BFFClientID, c.BFFClientSecret, e = loadBFFCredentials()
		if e != nil {
			return c, e
		}
		if c.BFFClientID == "" || c.BFFClientSecret == "" {
			return c, errors.New("DRIVE_BFF_CLIENT_ID and DRIVE_BFF_CLIENT_SECRET (or DRIVE_BFF_CREDENTIALS_FILE) are required when the BFF is enabled")
		}
		if len(c.BFFClientID) > 256 || strings.ContainsAny(c.BFFClientID, "\x00\r\n\t") || len(c.BFFClientSecret) > 4096 {
			return c, errors.New("DRIVE_BFF_CLIENT_ID or DRIVE_BFF_CLIENT_SECRET is invalid")
		}
		c.BFFScopes = scopeList("DRIVE_BFF_SCOPES", defaultBFFScopes)
		hasOpenID, hasOrganizations := false, false
		for _, scope := range c.BFFScopes {
			if scope == "openid" {
				hasOpenID = true
			}
			if scope == organizationsScope {
				hasOrganizations = true
			}
		}
		if !hasOpenID {
			return c, errors.New("DRIVE_BFF_SCOPES must contain openid")
		}
		if !hasOrganizations {
			return c, errors.New("DRIVE_BFF_SCOPES must contain " + organizationsScope)
		}
		c.BFFSessionTTL = time.Duration(positive(integer("DRIVE_BFF_SESSION_TTL_SECONDS", 28800), 28800)) * time.Second
		c.BFFTransactionTTL = time.Duration(positive(integer("DRIVE_BFF_TRANSACTION_TTL_SECONDS", 600), 600)) * time.Second
		if c.BFFSessionTTL < 5*time.Minute || c.BFFSessionTTL > 30*24*time.Hour {
			return c, errors.New("DRIVE_BFF_SESSION_TTL_SECONDS must be between 300 and 2592000")
		}
		if c.BFFTransactionTTL < time.Minute || c.BFFTransactionTTL > time.Hour || c.BFFTransactionTTL >= c.BFFSessionTTL {
			return c, errors.New("DRIVE_BFF_TRANSACTION_TTL_SECONDS must be between 60 and 3600 and shorter than the session TTL")
		}
		key, e := bffSecretBytes()
		if e != nil {
			return c, e
		}
		c.BFFSessionKey, e = decodeBFFSessionKey(key)
		if e != nil {
			return c, e
		}
		c.LogtoManagementURL = strings.TrimRight(env("DRIVE_LOGTO_MANAGEMENT_URL", ""), "/")
		if c.LogtoManagementURL == "" || !httpBaseURL(c.LogtoManagementURL) {
			return c, errors.New("DRIVE_LOGTO_MANAGEMENT_URL must be an http(s) origin for the internal Logto Core")
		}
		c.LogtoManagementResource = env("DRIVE_LOGTO_MANAGEMENT_RESOURCE", "https://default.logto.app/api")
		if strings.TrimSpace(c.LogtoManagementResource) == "" || strings.ContainsAny(c.LogtoManagementResource, "\x00\r\n\t ") {
			return c, errors.New("DRIVE_LOGTO_MANAGEMENT_RESOURCE must be a non-empty resource indicator")
		}
		c.LogtoManagementClientID, c.LogtoManagementClientSecret, e = loadManagementCredentials()
		if e != nil {
			return c, e
		}
		if c.LogtoManagementClientID == "" || c.LogtoManagementClientSecret == "" {
			return c, errors.New("Logto Management API credentials are required when the BFF is enabled (DRIVE_LOGTO_MANAGEMENT_CLIENT_ID/SECRET or a credentials file)")
		}
		if len(c.LogtoManagementClientID) > 256 || strings.ContainsAny(c.LogtoManagementClientID, "\x00\r\n\t") || len(c.LogtoManagementClientSecret) > 4096 {
			return c, errors.New("Logto Management API client ID or secret is invalid")
		}
	}
	if c.StorageMode == "local" {
		c.LocalOriginalRoot = env("DRIVE_LOCAL_ORIGINAL_ROOT", "/tmp/clouddrive-originals")
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("DRIVE_ORIGINAL_STORE"))) {
	case "", "ocis":
	case "local":
		if c.StorageMode != "local" {
			return c, errors.New("DRIVE_ORIGINAL_STORE=local requires DRIVE_STORAGE_MODE=local")
		}
		publicURL := c.BFFPublicURL
		if publicURL == "" {
			publicURL = c.PublicURL
		}
		if !localPublicHost(publicURL) {
			return c, errors.New("DRIVE_ORIGINAL_STORE=local is allowed only for a localhost public URL")
		}
		c.LocalOriginalStore = true
	case "s3":
		c.S3OriginalStore = true
		c.S3OriginalEndpoint = env("DRIVE_S3_ORIGINAL_ENDPOINT", os.Getenv("DRIVE_S3_ENDPOINT"))
		c.S3OriginalRegion = env("DRIVE_S3_ORIGINAL_REGION", env("DRIVE_S3_REGION", "us-east-1"))
		c.S3OriginalBucket = env("DRIVE_S3_ORIGINAL_BUCKET", env("DRIVE_S3_ARTIFACT_BUCKET", "drive-v2"))
		c.S3OriginalPrefix = env("DRIVE_S3_ORIGINAL_PREFIX", "originals/")
		c.S3OriginalTempDir = env("DRIVE_S3_ORIGINAL_TEMP_DIR", "/tmp/clouddrive-originals-upload")
		c.S3OriginalForcePathStyle = strings.EqualFold(env("DRIVE_S3_ORIGINAL_FORCE_PATH_STYLE", "true"), "true")
		c.S3OriginalMaxUploadChunkBytes = 100 << 20
		if c.S3OriginalEndpoint == "" || c.S3OriginalBucket == "" {
			return c, errors.New("DRIVE_ORIGINAL_STORE=s3 requires DRIVE_S3_ORIGINAL_ENDPOINT and DRIVE_S3_ORIGINAL_BUCKET")
		}
		if c.OCISURL == "" {
			// A stable native-instance label is part of the space identity. The
			// S3 store never dereferences it, but spaces and revisions do.
			c.OCISURL = "s3://" + c.S3OriginalBucket
		}
	default:
		return c, errors.New("DRIVE_ORIGINAL_STORE must be ocis, local or s3")
	}
	if c.DatabaseURL == "" {
		return c, errors.New("DRIVE_DATABASE_URL is required")
	}
	if c.StorageMode != "s3" && c.StorageMode != "local" {
		return c, errors.New("DRIVE_STORAGE_MODE must be local or s3")
	}
	if len(c.MasterKeys) > 0 && c.DelegationKeyFile == "" {
		return c, errors.New("DRIVE_MASTER_KEYS requires DRIVE_DELEGATION_KEY_FILE")
	}
	if c.ExternalWriteEnabled && c.DelegationKeyFile == "" {
		return c, errors.New("DRIVE_EXTERNAL_WRITE_ENABLED requires DRIVE_DELEGATION_KEY_FILE")
	}
	return c, nil
}
