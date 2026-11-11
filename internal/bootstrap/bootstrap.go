package bootstrap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/artifactstore"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/converters"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/delegation"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/identity"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/localoriginal"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/ocis"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/s3original"
	"github.com/agentclouddrive/agent-clouddrive/internal/adapters/search"
	"github.com/agentclouddrive/agent-clouddrive/internal/application"
	"github.com/agentclouddrive/agent-clouddrive/internal/application/core"
	"github.com/agentclouddrive/agent-clouddrive/internal/bff"
	"github.com/agentclouddrive/agent-clouddrive/internal/config"
	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"os"
	"time"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func newHTTPClient() (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if p := os.Getenv("DRIVE_CA_CERT_FILE"); p != "" {
		pem, e := os.ReadFile(p)
		if e != nil {
			return nil, e
		}
		roots, e := x509.SystemCertPool()
		if e != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid DRIVE_CA_CERT_FILE")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport, Timeout: 0}, nil
}

func Open(ctx context.Context) (*application.Service, func(), error) {
	cfg, e := config.LoadService()
	if e != nil {
		return nil, nil, e
	}
	return openWithConfig(ctx, cfg)
}

func openWithConfig(ctx context.Context, cfg config.Config) (*application.Service, func(), error) {
	pool, e := pgxpool.New(ctx, cfg.DatabaseURL)
	if e != nil {
		return nil, nil, e
	}
	closeFn := func() { pool.Close() }
	if e = pool.Ping(ctx); e != nil {
		closeFn()
		return nil, nil, e
	}
	client, e := newHTTPClient()
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	var original ports.OriginalStore
	if cfg.S3OriginalStore {
		ak, er := config.Secret("DRIVE_S3_ORIGINAL_ACCESS_KEY")
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		sk, er := config.Secret("DRIVE_S3_ORIGINAL_SECRET_KEY")
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		if ak == "" || sk == "" {
			ak, sk = "", ""
			if ak, er = config.Secret("DRIVE_S3_ACCESS_KEY"); er != nil {
				closeFn()
				return nil, nil, er
			}
			if sk, er = config.Secret("DRIVE_S3_SECRET_KEY"); er != nil {
				closeFn()
				return nil, nil, er
			}
		}
		if ak == "" || sk == "" {
			closeFn()
			return nil, nil, errors.New("S3 original store credentials are required")
		}
		original, e = s3original.New(s3original.Config{
			Endpoint: cfg.S3OriginalEndpoint, Region: cfg.S3OriginalRegion, Bucket: cfg.S3OriginalBucket,
			Prefix: cfg.S3OriginalPrefix, AccessKey: ak, SecretKey: sk,
			ForcePathStyle: cfg.S3OriginalForcePathStyle, Instance: cfg.OCISURL,
			TempDir: cfg.S3OriginalTempDir, MaxUploadChunkBytes: cfg.S3OriginalMaxUploadChunkBytes,
			Client: client,
		})
	} else if cfg.LocalOriginalStore {
		original, e = localoriginal.New(localoriginal.Config{Root: cfg.LocalOriginalRoot, Instance: cfg.OCISURL, MaxUploadChunkBytes: 100 << 20})
	} else {
		original, e = ocis.New(ocis.Config{URL: cfg.OCISURL, Instance: cfg.OCISURL, InstanceAliases: []string{cfg.SpaceProvisionerNativeInstance}, Client: client, MaxUploadChunkBytes: 100 << 20, VerifiedRevisionRead: cfg.AllowUnverifiedOCIS, VerifiedMoveHistory: cfg.AllowUnverifiedOCIS, VerifiedConditionalOverwrite: cfg.AllowUnverifiedOCIS})
	}
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	var jobProvider ports.JobCredentialProvider
	if cfg.OCISServiceTokenURL != "" {
		provider, er := ocis.NewServiceCredential(ocis.ServiceCredentialConfig{TokenURL: cfg.OCISServiceTokenURL, ClientID: cfg.OCISServiceClientID, ClientSecret: cfg.OCISServiceClientSecret, Audience: cfg.OCISServiceAudience, Scopes: cfg.OCISServiceScopes, TTL: cfg.JobCredentialTTL, Verified: cfg.AllowUnverifiedOCIS && cfg.DelegationVerified, Client: client})
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		jobProvider = provider
	}
	var writeProvider ports.JobCredentialProvider
	if cfg.OCISWriteServiceTokenURL != "" {
		provider, er := ocis.NewServiceCredential(ocis.ServiceCredentialConfig{TokenURL: cfg.OCISWriteServiceTokenURL, ClientID: cfg.OCISWriteServiceClientID, ClientSecret: cfg.OCISWriteServiceClientSecret, Audience: cfg.OCISWriteServiceAudience, Scopes: cfg.OCISWriteServiceScopes, TTL: cfg.OCISWriteServiceTTL, Verified: cfg.OCISWriteServiceVerified, AllowWrite: true, Client: client})
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		writeProvider = provider
	}
	var spaceProvisioner ports.SpaceProvisioner
	if cfg.SpaceProvisionerEnabled {
		provider, er := ocis.NewSpaceProvisioner(ocis.SpaceProvisionerConfig{URL: cfg.OCISURL, Instance: cfg.SpaceProvisionerNativeInstance, TokenURL: cfg.SpaceProvisionerTokenURL, ClientID: cfg.SpaceProvisionerClientID, ClientSecret: cfg.SpaceProvisionerClientSecret, Audience: cfg.SpaceProvisionerAudience, Scopes: cfg.SpaceProvisionerScopes, Verified: cfg.SpaceProvisionerVerified, Client: client})
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		spaceProvisioner = provider
	}
	externalWriteIssuers := map[string]bool{}
	for _, issuer := range cfg.ExternalWriteIssuers {
		externalWriteIssuers[issuer] = true
	}
	if cfg.ExternalWriteEnabled && (writeProvider == nil || len(externalWriteIssuers) == 0) {
		closeFn()
		return nil, nil, errors.New("external writes enabled without a configured write service credential or allowed issuer")
	}
	// v1 Keycloak identity is built only for the Keycloak provider. A Logto
	// deployment never requires Keycloak credentials or a service-account file.
	var identityPort ports.IdentityAdapter
	var delegationConfig *application.DelegationConfig
	if cfg.AuthProvider != "logto" {
		creds, e := identity.LoadServiceCredentials(os.Getenv("DRIVE_IDENTITY_SERVICE_CREDENTIAL_FILE"))
		if e != nil {
			closeFn()
			return nil, nil, e
		}
		ident, e := identity.NewKeycloak(identity.Config{Issuer: cfg.OIDCIssuer, Audience: cfg.Audience, Resource: cfg.MCPURL, JWKSURL: os.Getenv("DRIVE_OIDC_JWKS_URL"), AdminURL: os.Getenv("DRIVE_KEYCLOAK_ADMIN_URL"), TokenURL: os.Getenv("DRIVE_OIDC_TOKEN_URL"), ServiceClientID: creds.ClientID, ServiceClientSecret: creds.ClientSecret, ExchangeClientID: creds.ExchangeClientID, ExchangeClientSecret: creds.ExchangeClientSecret, OCISAudience: cfg.OCISAudience, DelegationVerified: os.Getenv("DRIVE_DELEGATION_VERIFIED") == "true", Client: client})
		if e != nil {
			closeFn()
			return nil, nil, e
		}
		identityPort = ident
		if keyFile := cfg.DelegationKeyFile; keyFile != "" {
			key, e := os.ReadFile(keyFile)
			if e != nil {
				closeFn()
				return nil, nil, e
			}
			tokenURL := env("DRIVE_OIDC_TOKEN_URL", cfg.OIDCIssuer+"/protocol/openid-connect/token")
			wrapped, e := delegation.New(delegation.Config{Base: ident, DB: pool, Issuer: cfg.OIDCIssuer, TokenURL: tokenURL, ClientID: creds.BackgroundClientID, ClientSecret: creds.BackgroundClientSecret, Key: key, Client: client, Verified: os.Getenv("DRIVE_DELEGATION_VERIFIED") == "true", JobCredentialMode: cfg.JobCredentialMode, JobCredentialProvider: jobProvider, WriteCredential: writeProvider, ExternalWriteIssuers: externalWriteIssuers, ExternalWriteEnabled: cfg.ExternalWriteEnabled})
			if e != nil {
				closeFn()
				return nil, nil, e
			}
			identityPort = wrapped
			delegationConfig = &application.DelegationConfig{ClientID: creds.BackgroundClientID, ClientSecret: creds.BackgroundClientSecret, AuthorizationURL: cfg.OIDCIssuer + "/protocol/openid-connect/auth", TokenURL: tokenURL, CallbackURL: cfg.PublicURL + "/v1/delegation/callback", Key: key, HTTP: client}
		}
	}
	var artifacts ports.ArtifactStore
	if cfg.StorageMode == "local" {
		artifacts, e = artifactstore.NewLocal(cfg.ArtifactRoot, 128<<20)
	} else {
		ak, er := config.Secret("DRIVE_S3_ACCESS_KEY")
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		sk, er := config.Secret("DRIVE_S3_SECRET_KEY")
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		artifacts, e = artifactstore.NewS3(artifactstore.S3Config{Endpoint: os.Getenv("DRIVE_S3_ENDPOINT"), Region: env("DRIVE_S3_REGION", "us-east-1"), Bucket: env("DRIVE_S3_ARTIFACT_BUCKET", "clouddrive-artifacts"), AccessKey: ak, SecretKey: sk, ForcePathStyle: env("DRIVE_S3_FORCE_PATH_STYLE", "true") == "true", MaxObjectBytes: 128 << 20, Client: client})
	}
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	index, e := search.New(search.Config{URL: cfg.MeiliURL, APIKey: cfg.MeiliKey, Index: cfg.MeiliIndex, Client: client})
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	secret, e := config.Secret("DRIVE_CONVERTER_TOKEN")
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	conv, e := converters.New(converters.Config{BaseURL: cfg.AnyDocURL, BearerToken: secret, MaxResponseBytes: 128 << 20, Timeout: 10 * time.Minute, Client: client})
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	preview, e := converters.New(converters.Config{BaseURL: cfg.PreviewURL, BearerToken: secret, MaxResponseBytes: 128 << 20, Timeout: 10 * time.Minute, Client: client})
	if e != nil {
		closeFn()
		return nil, nil, e
	}
	svc := &application.Service{DB: pool, Config: cfg, Original: original, Artifacts: artifacts, Identity: identityPort, Search: index, Converter: conv, Preview: preview, Delegation: delegationConfig, MasterKeyStatus: core.NewMasterKeyStatusCache(), SpaceProvisioner: spaceProvisioner}
	if cfg.AuthProvider == "logto" && cfg.BFFIssuer != "" && cfg.BFFAudience != "" {
		// Self-contained original stores (local preview or the private S3/RustFS
		// store) ignore the delegated credential, but the application still asks
		// for one before dispatching native writes. Issue a local placeholder in
		// both cases; an external oCIS store must never receive it.
		apiIdentity, er := identity.NewLogtoAPI(identity.LogtoConfig{Issuer: cfg.BFFIssuer, Audience: cfg.BFFAudience, Client: client, LocalCredential: cfg.LocalOriginalStore || cfg.S3OriginalStore})
		if er != nil {
			closeFn()
			return nil, nil, er
		}
		svc.V2Identity = apiIdentity
	}
	return svc, closeFn, nil
}

// OpenAPI opens the application and, only when DRIVE_BFF_ENABLED/AuthProvider
// enables it, constructs the optional Logto BFF. Other commands continue to use
// Open and never initialize browser-session infrastructure.
func OpenAPI(ctx context.Context) (*application.Service, *bff.Service, func(), error) {
	cfg, e := config.Load()
	if e != nil {
		return nil, nil, nil, e
	}
	svc, closeFn, e := openWithConfig(ctx, cfg)
	if e != nil {
		return nil, nil, nil, e
	}
	if !svc.Config.BFFEnabled {
		return svc, nil, closeFn, nil
	}
	client, e := newHTTPClient()
	if e != nil {
		closeFn()
		return nil, nil, nil, e
	}
	provider, e := identity.NewLogto(identity.LogtoConfig{
		Issuer:       svc.Config.BFFIssuer,
		ClientID:     svc.Config.BFFClientID,
		ClientSecret: svc.Config.BFFClientSecret,
		Audience:     svc.Config.BFFAudience,
		RedirectURI:  svc.Config.BFFRedirectURI,
		Scopes:       svc.Config.BFFScopes,
		Client:       client,
	})
	if e != nil {
		closeFn()
		return nil, nil, nil, e
	}
	store, e := bff.NewPostgresStore(svc.DB)
	if e != nil {
		closeFn()
		return nil, nil, nil, e
	}
	provisioner, e := identity.NewManagement(identity.ManagementConfig{
		URL:          svc.Config.LogtoManagementURL,
		Resource:     svc.Config.LogtoManagementResource,
		ClientID:     svc.Config.LogtoManagementClientID,
		ClientSecret: svc.Config.LogtoManagementClientSecret,
		Client:       client,
	})
	if e != nil {
		closeFn()
		return nil, nil, nil, e
	}
	browser, e := bff.New(bff.Config{
		Issuer:                svc.Config.BFFIssuer,
		ClientID:              svc.Config.BFFClientID,
		ClientSecret:          svc.Config.BFFClientSecret,
		RedirectURI:           svc.Config.BFFRedirectURI,
		Audience:              svc.Config.BFFAudience,
		PublicURL:             svc.Config.BFFPublicURL,
		PostLogoutRedirectURI: svc.Config.BFFPostLogoutRedirectURI,
		Scopes:                svc.Config.BFFScopes,
		SessionTTL:            svc.Config.BFFSessionTTL,
		TransactionTTL:        svc.Config.BFFTransactionTTL,
		SessionKey:            svc.Config.BFFSessionKey,
		InsecureCookie:        svc.Config.BFFInsecureCookie,
		OrganizationScoped:    true,
		Provisioner:           provisioner,
	}, provider, store)
	if e != nil {
		closeFn()
		return nil, nil, nil, e
	}
	return svc, browser, closeFn, nil
}
