package application

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

type recordingEventIdentity struct {
	mutationIdentity
	mu      sync.Mutex
	issuers []string
}

func (r *recordingEventIdentity) IdentityEvents(_ context.Context, issuer, anchor string) (ports.IdentityEventBatch, error) {
	r.mu.Lock()
	r.issuers = append(r.issuers, issuer)
	r.mu.Unlock()
	return ports.IdentityEventBatch{Anchor: "recording-anchor", Continuous: anchor == "recording-anchor"}, nil
}

func (r *recordingEventIdentity) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.issuers...)
}

// A principal left behind by another deployment must not widen or block this
// deployment's identity-event sync. Only configured issuers are queried.
func TestIdentitySyncUsesOnlyConfiguredIssuers(t *testing.T) {
	s, _, _ := mutationFixture(t)
	ctx := context.Background()
	s.Config.BFFIssuer = "https://bff.example/oidc"
	s.Config.OIDCIssuer = "test"
	s.Config.ExternalSpaceIssuers = []string{"external-idp"}
	s.Identity = &recordingEventIdentity{}
	for _, statement := range []string{
		`INSERT INTO principals(issuer,subject) VALUES('https://drive.localhost/oidc','legacy-user')`,
		`INSERT INTO principals(issuer,subject) VALUES('external-idp','external-user')`,
		`DELETE FROM identity_event_cursors`,
	} {
		if _, e := s.DB.Exec(ctx, statement); e != nil {
			t.Fatal(e)
		}
	}
	var legacyEpoch int64
	if e := s.DB.QueryRow(ctx, `SELECT identity_epoch FROM principals WHERE issuer='https://drive.localhost/oidc'`).Scan(&legacyEpoch); e != nil {
		t.Fatal(e)
	}
	if e := s.syncIdentityEvents(ctx); e != nil {
		t.Fatalf("legacy principals must not fail sync: %v", e)
	}
	source := s.Identity.(*recordingEventIdentity)
	seen := map[string]int{}
	for _, issuer := range source.calls() {
		seen[issuer]++
	}
	if seen["test"] != 1 || seen["external-idp"] != 1 || len(seen) != 2 {
		t.Fatalf("identity events queried for unexpected issuers: %v", seen)
	}
	var cursors int
	if e := s.DB.QueryRow(ctx, `SELECT count(*) FROM identity_event_cursors WHERE source IN ('https://drive.localhost/oidc','https://bff.example/oidc')`).Scan(&cursors); e != nil || cursors != 0 {
		t.Fatalf("legacy/BFF issuers must not create cursors: %d %v", cursors, e)
	}
	if e := s.DB.QueryRow(ctx, `SELECT count(*) FROM identity_event_cursors WHERE source='test'`).Scan(&cursors); e != nil || cursors != 1 {
		t.Fatalf("configured issuer must still sync: %d %v", cursors, e)
	}
	var after int64
	if e := s.DB.QueryRow(ctx, `SELECT identity_epoch FROM principals WHERE issuer='https://drive.localhost/oidc'`).Scan(&after); e != nil || after != legacyEpoch {
		t.Fatalf("legacy issuer epoch moved: %d -> %d (%v)", legacyEpoch, after, e)
	}
}

// In the Logto/BFF deployment the v1 identity adapter is intentionally nil.
// Existing legacy principals plus missing cursors must not turn share creation
// or "shared with me" into a dependency outage.
func TestShareAndReceivedSharesTolerateLegacyIssuerWithoutIdentity(t *testing.T) {
	s, owner, fid := shareLifecycleFixture(t)
	ctx := context.Background()
	s.Config.BFFIssuer = "https://bff.example/oidc"
	s.Config.PublicURL = "https://drive.test"
	s.Identity = nil
	s.V2Identity = nil
	for _, statement := range []string{
		`INSERT INTO principals(issuer,subject) VALUES('https://drive.localhost/oidc','legacy-user')`,
		`DELETE FROM identity_event_cursors`,
	} {
		if _, e := s.DB.Exec(ctx, statement); e != nil {
			t.Fatal(e)
		}
	}

	readerID := id()
	if _, e := s.DB.Exec(ctx, `INSERT INTO principals(id,issuer,subject) VALUES($1,$2,'reader')`, readerID, owner.Subject.Issuer); e != nil {
		t.Fatal(e)
	}
	reader := owner
	reader.Principal.ID = readerID
	reader.Subject.Subject = "reader"

	pending, e := s.RequestShare(ctx, owner, Object{"file_id": fid, "audience_type": "user", "audience_id": readerID, "version_policy": "latest", "rights": []string{"read", "download"}})
	if e != nil {
		t.Fatalf("share request failed with a legacy principal present: %v", e)
	}
	if _, e = s.ApproveShare(ctx, owner, str(pending.(Object), "id")); e != nil {
		t.Fatalf("share approval failed with a legacy principal present: %v", e)
	}
	listed, e := s.Shared(ctx, reader)
	if e != nil {
		t.Fatalf("shared-with-me failed without a v2 identity adapter: %v", e)
	}
	items := listed.(Object)["items"].([]Object)
	if len(items) != 1 || str(items[0]["file"].(Object), "id") != fid {
		t.Fatalf("received share missing: %#v", items)
	}

	link, e := s.RequestShare(ctx, owner, Object{"file_id": fid, "audience_type": "link", "version_policy": "latest", "rights": []string{"preview"}})
	if e != nil {
		t.Fatal(e)
	}
	grant, e := s.ApproveShare(ctx, owner, str(link.(Object), "id"))
	if e != nil {
		t.Fatal(e)
	}
	public := str(grant.(Object), "public_url")
	if !strings.HasPrefix(public, "https://drive.test/s/") || str(grant.(Object), "url") != public {
		t.Fatalf("public share URL missing or unusable: %q", public)
	}
	if _, _, e = s.linkFile(ctx, strings.TrimPrefix(public, "https://drive.test/s/"), ""); e != nil {
		t.Fatalf("anonymous public share cannot be opened: %v", e)
	}
	var cursorCount int
	if e = s.DB.QueryRow(ctx, `SELECT count(*) FROM identity_event_cursors WHERE source='https://drive.localhost/oidc'`).Scan(&cursorCount); e != nil || cursorCount != 0 {
		t.Fatalf("legacy issuer unexpectedly gained a cursor: %d %v", cursorCount, e)
	}
}
