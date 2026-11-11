package delegation

import (
	"context"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/application/core"
	"github.com/agentclouddrive/agent-clouddrive/internal/config"
	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

type grantIdentity struct{ granted bool }

func (g grantIdentity) ValidateToken(context.Context, string, ports.TokenRequirements) (ports.Subject, error) {
	return ports.Subject{}, nil
}
func (g grantIdentity) SubjectStatus(context.Context, string, string) (ports.SubjectStatus, error) {
	return ports.SubjectStatus{}, nil
}
func (g grantIdentity) Groups(context.Context, string, string) ([]string, error) { return nil, nil }
func (g grantIdentity) DelegatedCredential(context.Context, ports.DelegationRequest) (ports.Credential, error) {
	return ports.Credential{}, nil
}
func (g grantIdentity) StoreGrant(context.Context, ports.Subject, string, []string) error { return nil }
func (g grantIdentity) HasGrant(context.Context, ports.Subject) (bool, error) {
	return g.granted, nil
}
func (g grantIdentity) Revoke(context.Context, ports.Subject) error { return nil }

type plainIdentity struct{}

func (plainIdentity) ValidateToken(context.Context, string, ports.TokenRequirements) (ports.Subject, error) {
	return ports.Subject{}, nil
}
func (plainIdentity) SubjectStatus(context.Context, string, string) (ports.SubjectStatus, error) {
	return ports.SubjectStatus{}, nil
}
func (plainIdentity) Groups(context.Context, string, string) ([]string, error) { return nil, nil }
func (plainIdentity) DelegatedCredential(context.Context, ports.DelegationRequest) (ports.Credential, error) {
	return ports.Credential{}, nil
}

func TestStatusEnabledForSelfContainedOriginalStores(t *testing.T) {
	for name, cfg := range map[string]config.Config{
		"s3":    {S3OriginalStore: true},
		"local": {LocalOriginalStore: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := New(core.Deps{Config: cfg}).Status(context.Background(), core.Actor{})
			if err != nil {
				t.Fatal(err)
			}
			if got.(core.Object)["enabled"] != true {
				t.Fatalf("status = %#v, want enabled", got)
			}
		})
	}
}

func TestStatusFollowsDelegationGrantForOCIS(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity ports.IdentityAdapter
		want     bool
	}{
		{"no grant", grantIdentity{}, false},
		{"granted", grantIdentity{granted: true}, true},
		{"identity without grant vault", plainIdentity{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := New(core.Deps{Config: config.Config{}, Identity: tc.identity}).Status(context.Background(), core.Actor{})
			if err != nil {
				t.Fatal(err)
			}
			if got.(core.Object)["enabled"] != tc.want {
				t.Fatalf("status = %#v, want enabled=%v", got, tc.want)
			}
		})
	}
}

func TestOfflineVerifierEncryptionBoundToPrincipal(t *testing.T) {
	key := make([]byte, 32)
	cipher, e := sealSecret(key, []byte("verifier"), []byte("owner"))
	if e != nil {
		t.Fatal(e)
	}
	plain, e := openSecret(key, cipher, []byte("owner"))
	if e != nil || string(plain) != "verifier" {
		t.Fatal(e)
	}
	if _, e = openSecret(key, cipher, []byte("other")); e == nil {
		t.Fatal("wrong principal decrypted")
	}
	cipher[len(cipher)-1] ^= 1
	if _, e = openSecret(key, cipher, []byte("owner")); e == nil {
		t.Fatal("tampered ciphertext accepted")
	}
}
