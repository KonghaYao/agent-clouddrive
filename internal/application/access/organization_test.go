package access

import (
	"context"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/application/core"
	"github.com/agentclouddrive/agent-clouddrive/internal/domain"
	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// organizationActors creates the drive principals used by the isolation test.
// Two users in the same Logto organization must share one principal; a user in
// another organization must never see that principal's space or files.
func organizationActors(t *testing.T, s *Service, issuer string) (core.Actor, core.Actor, core.Actor) {
	t.Helper()
	ctx := context.Background()
	auth := func(user, org string) core.Actor {
		sub := ports.Subject{
			Issuer: issuer, Subject: user, OrganizationID: org,
			ClientID: s.d.Config.BFFClientID, Scopes: []string{"drive.read"},
		}
		actor, e := s.finishOrganizationAuthentication(ctx, sub, "token-"+user)
		if e != nil {
			t.Fatalf("organization authentication for %s/%s: %v", user, org, e)
		}
		return actor
	}
	return auth("user-a", "org-a"), auth("user-b", "org-a"), auth("user-c", "org-b")
}

func TestOrganizationPrincipalsShareOneDrive(t *testing.T) {
	pool, deps := masterKeyDB(t)
	ctx := context.Background()
	deps.Config.OCISURL = "http://original.test"
	deps.Config.BFFClientID = "logto-bff"
	deps.Config.DefaultQuota = 100 << 20
	s := New(deps)

	a, b, other := organizationActors(t, s, "https://logto.test/oidc")
	if a.Principal.ID == "" || a.Principal.ID != b.Principal.ID {
		t.Fatalf("members of one organization did not share a principal: %q vs %q", a.Principal.ID, b.Principal.ID)
	}
	if other.Principal.ID == a.Principal.ID {
		t.Fatal("a different organization reused the drive principal")
	}
	if a.Principal.Type != domain.ActorUser || a.Subject.OrganizationID != "org-a" {
		t.Fatalf("organization actor projection is wrong: %+v %+v", a.Principal, a.Subject)
	}

	spaceA, e := s.Space(ctx, a)
	if e != nil {
		t.Fatal(e)
	}
	spaceB, e := s.Space(ctx, b)
	if e != nil || core.Str(spaceB, "id") != core.Str(spaceA, "id") {
		t.Fatalf("same organization resolved different spaces: %v %v", spaceB, e)
	}
	spaceOther, e := s.Space(ctx, other)
	if e != nil {
		t.Fatal(e)
	}
	if core.Str(spaceOther, "id") == core.Str(spaceA, "id") {
		t.Fatal("different organizations resolved the same space")
	}
	if core.Str(spaceA, "organization_id") != "org-a" || core.Str(spaceA, "native_space_id") != "org-"+a.Principal.ID {
		t.Fatalf("organization space is not bound to the organization: %+v", spaceA)
	}

	var principals, quotas, spaces int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM principals WHERE organization_id IN ('org-a','org-b')`).Scan(&principals); e != nil || principals != 2 {
		t.Fatalf("organization principal count = %d, %v", principals, e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM quota_accounts WHERE owner_id IN ($1,$2)`, a.Principal.ID, other.Principal.ID).Scan(&quotas); e != nil || quotas != 2 {
		t.Fatalf("organization quota count = %d, %v", quotas, e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM spaces WHERE organization_id IN ('org-a','org-b')`).Scan(&spaces); e != nil || spaces != 2 {
		t.Fatalf("organization space count = %d, %v", spaces, e)
	}
}

func TestOrganizationFileIsolation(t *testing.T) {
	pool, deps := masterKeyDB(t)
	ctx := context.Background()
	deps.Config.OCISURL = "http://original.test"
	deps.Config.BFFClientID = "logto-bff"
	s := New(deps)

	a, _, other := organizationActors(t, s, "https://logto.test/oidc")
	spaceA, e := s.Space(ctx, a)
	if e != nil {
		t.Fatal(e)
	}
	fid := core.ID()
	if _, e = pool.Exec(ctx, `INSERT INTO files(id,owner_id,space_id,name,path,kind,native_instance,native_resource_id) VALUES($1,$2,$3,'secret','/secret','file','http://original.test','res-secret')`, fid, a.Principal.ID, core.Str(spaceA, "id")); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Owned(ctx, a, fid, domain.ActionRead); e != nil {
		t.Fatalf("owner organization could not read its file: %v", e)
	}
	if _, e = s.Owned(ctx, other, fid, domain.ActionRead); domain.ErrorCode(e) != domain.NotFound {
		t.Fatalf("another organization saw the file: %v (code %s)", e, domain.ErrorCode(e))
	}
}
