package acceptance

import (
	"fmt"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdhttp"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdmcp"
)

// Grant management over REST and MCP, including owner-only enforcement,
// immediate effect and the last-owner invariant.
func TestGrantManagement(t *testing.T) {
	e := newEnv(t)
	aliceID := "acc-grant-alice-" + randHex(t)
	bobID := "acc-grant-bob-" + randHex(t)
	carolID := "acc-grant-carol-" + randHex(t)
	aliceToken := "alice-" + randHex(t)
	bobToken := "bob-" + randHex(t)
	carolToken := "carol-" + randHex(t)
	auth, err := acdauth.Load(e.writeActorsFile(t, map[string]string{
		aliceID: aliceToken, bobID: bobToken, carolID: carolToken,
	}))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(discardWriter{}, nil))
	mcpHandler := acdmcp.Handler(e.store, auth, logger)
	srv := httptest.NewServer(acdhttp.New(e.store, auth, logger, mcpHandler).Handler())
	t.Cleanup(srv.Close)
	base := srv.URL

	status, raw := doJSON(t, "POST", base+"/v2/spaces", aliceToken, map[string]any{
		"request_id": "a25-space", "name": "grants", "mode": "free",
	})
	if status != 201 {
		t.Fatalf("create space: %d %s", status, raw)
	}
	var space struct {
		ID string `json:"id"`
	}
	decodeJSON(t, raw, &space)
	grantsURL := base + "/v2/spaces/" + space.ID + "/grants"

	status, raw = doJSON(t, "GET", grantsURL, aliceToken, nil)
	if status != 200 {
		t.Fatalf("list grants: %d %s", status, raw)
	}
	var listed struct {
		Grants []struct {
			ActorID string `json:"actor_id"`
			Role    string `json:"role"`
		} `json:"grants"`
	}
	decodeJSON(t, raw, &listed)
	if len(listed.Grants) != 1 || listed.Grants[0].ActorID != aliceID || listed.Grants[0].Role != "owner" {
		t.Fatalf("initial grants: %+v", listed.Grants)
	}

	// Owner grants reader; Bob can read immediately but cannot write or manage.
	status, raw = doJSON(t, "PUT", grantsURL+"/"+bobID, aliceToken, map[string]any{"role": "reader"})
	if status != 200 {
		t.Fatalf("grant reader: %d %s", status, raw)
	}
	var grant struct {
		ActorID   string `json:"actor_id"`
		SpaceID   string `json:"space_id"`
		Role      string `json:"role"`
		CreatedAt string `json:"created_at"`
	}
	decodeJSON(t, raw, &grant)
	if grant.ActorID != bobID || grant.SpaceID != space.ID || grant.Role != "reader" || grant.CreatedAt == "" {
		t.Fatalf("grant response: %+v", grant)
	}
	if status, raw = doJSON(t, "GET", base+"/v2/spaces/"+space.ID, bobToken, nil); status != 200 {
		t.Fatalf("bob read after grant: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", bobToken, map[string]any{
		"request_id": "a25-bob-reader", "path": "/reader.md", "data_base64": b64([]byte("no")),
	}); status != 403 {
		t.Fatalf("bob reader write: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "GET", grantsURL, bobToken, nil); status != 403 {
		t.Fatalf("bob reader list grants: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "PUT", grantsURL+"/"+carolID, bobToken, map[string]any{"role": "reader"}); status != 403 {
		t.Fatalf("bob reader grant: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "DELETE", grantsURL+"/"+bobID, bobToken, nil); status != 403 {
		t.Fatalf("bob reader revoke: %d %s", status, raw)
	}
	isErr, _, text := mcpTool(t, base, bobToken, "grant_list", map[string]any{"space_id": space.ID})
	if !isErr || mcpErrorCode(t, text) != "forbidden" {
		t.Fatalf("bob MCP grant_list: %v %s", isErr, text)
	}
	isErr, _, text = mcpTool(t, base, bobToken, "grant_set", map[string]any{
		"space_id": space.ID, "actor_id": carolID, "role": "reader",
	})
	if !isErr || mcpErrorCode(t, text) != "forbidden" {
		t.Fatalf("bob MCP grant_set: %v %s", isErr, text)
	}
	isErr, _, text = mcpTool(t, base, bobToken, "grant_revoke", map[string]any{
		"space_id": space.ID, "actor_id": bobID,
	})
	if !isErr || mcpErrorCode(t, text) != "forbidden" {
		t.Fatalf("bob MCP grant_revoke: %v %s", isErr, text)
	}

	// MCP upgrades Bob to writer; REST observes it immediately.
	isErr, set, text := mcpTool(t, base, aliceToken, "grant_set", map[string]any{
		"space_id": space.ID, "actor_id": bobID, "role": "writer",
	})
	if isErr {
		t.Fatalf("MCP grant_set writer: %s", text)
	}
	if fmt.Sprint(set["role"]) != "writer" || fmt.Sprint(set["actor_id"]) != bobID {
		t.Fatalf("MCP grant response: %+v", set)
	}
	status, raw = doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", bobToken, map[string]any{
		"request_id": "a25-bob-writer", "path": "/writer.md", "data_base64": b64([]byte("yes")),
	})
	if status != 201 {
		t.Fatalf("bob writer write: %d %s", status, raw)
	}

	// MCP lists the same grant REST sees, then downgrades and revokes.
	isErr, grants, text := mcpTool(t, base, aliceToken, "grant_list", map[string]any{"space_id": space.ID})
	if isErr {
		t.Fatalf("MCP grant_list: %s", text)
	}
	items, _ := grants["grants"].([]any)
	if len(items) != 2 {
		t.Fatalf("MCP grants: %+v", grants)
	}
	isErr, down, text := mcpTool(t, base, aliceToken, "grant_set", map[string]any{
		"space_id": space.ID, "actor_id": bobID, "role": "reader",
	})
	if isErr || fmt.Sprint(down["role"]) != "reader" {
		t.Fatalf("MCP downgrade: %v %s", isErr, text)
	}
	if status, raw = doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", bobToken, map[string]any{
		"request_id": "a25-bob-downgraded", "path": "/again.md", "data_base64": b64([]byte("no")),
	}); status != 403 {
		t.Fatalf("bob downgraded write: %d %s", status, raw)
	}
	isErr, revoked, text := mcpTool(t, base, aliceToken, "grant_revoke", map[string]any{
		"space_id": space.ID, "actor_id": bobID,
	})
	if isErr || revoked["revoked"] != true {
		t.Fatalf("MCP grant_revoke: %v %+v %s", isErr, revoked, text)
	}
	if status, raw = doJSON(t, "GET", base+"/v2/spaces/"+space.ID, bobToken, nil); status != 404 {
		t.Fatalf("bob after revoke: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", bobToken, map[string]any{
		"request_id": "a25-bob-revoked", "path": "/revoked.md", "data_base64": b64([]byte("no")),
	}); status != 404 {
		t.Fatalf("bob write after revoke: %d %s", status, raw)
	}

	// Non-members see 404 everywhere, including when they try to manage grants.
	if status, raw = doJSON(t, "GET", grantsURL, carolToken, nil); status != 404 {
		t.Fatalf("carol list grants: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "PUT", grantsURL+"/"+carolID, carolToken, map[string]any{"role": "reader"}); status != 404 {
		t.Fatalf("carol grant: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "DELETE", grantsURL+"/"+bobID, carolToken, nil); status != 404 {
		t.Fatalf("carol revoke: %d %s", status, raw)
	}
	isErr, _, text = mcpTool(t, base, carolToken, "grant_list", map[string]any{"space_id": space.ID})
	if !isErr || mcpErrorCode(t, text) != "not_found" {
		t.Fatalf("carol MCP grant_list: %v %s", isErr, text)
	}

	// The owner cannot remove or demote itself while it is the last owner.
	status, raw = doJSON(t, "PUT", grantsURL+"/"+aliceID, aliceToken, map[string]any{"role": "reader"})
	if status != 409 {
		t.Fatalf("demote last owner: %d %s", status, raw)
	}
	var problem struct {
		Error string `json:"error"`
	}
	decodeJSON(t, raw, &problem)
	if problem.Error != "path_conflict" {
		t.Fatalf("demote last owner error: %s", raw)
	}
	if status, raw = doJSON(t, "DELETE", grantsURL+"/"+aliceID, aliceToken, nil); status != 409 {
		t.Fatalf("revoke last owner: %d %s", status, raw)
	}
	isErr, _, text = mcpTool(t, base, aliceToken, "grant_revoke", map[string]any{
		"space_id": space.ID, "actor_id": aliceID,
	})
	if !isErr || mcpErrorCode(t, text) != "path_conflict" {
		t.Fatalf("MCP revoke last owner: %v %s", isErr, text)
	}
	isErr, _, text = mcpTool(t, base, aliceToken, "grant_set", map[string]any{
		"space_id": space.ID, "actor_id": aliceID, "role": "reader",
	})
	if !isErr || mcpErrorCode(t, text) != "path_conflict" {
		t.Fatalf("MCP demote last owner: %v %s", isErr, text)
	}

	// Strict request bodies and role values are rejected.
	if status, raw = doJSON(t, "PUT", grantsURL+"/"+bobID, aliceToken, map[string]any{
		"role": "reader", "unknown": true,
	}); status != 400 {
		t.Fatalf("grant unknown field: %d %s", status, raw)
	}
	if status, raw = doJSON(t, "PUT", grantsURL+"/"+bobID, aliceToken, map[string]any{"role": "admin"}); status != 400 {
		t.Fatalf("grant invalid role: %d %s", status, raw)
	}

	// The final state is exactly the owner.
	status, raw = doJSON(t, "GET", grantsURL, aliceToken, nil)
	if status != 200 {
		t.Fatalf("final list grants: %d %s", status, raw)
	}
	decodeJSON(t, raw, &listed)
	if len(listed.Grants) != 1 || listed.Grants[0].ActorID != aliceID || listed.Grants[0].Role != "owner" {
		t.Fatalf("final grants: %+v", listed.Grants)
	}
	t.Logf("A25 space=%s bob=%s carol=%s", space.ID, bobID, carolID)
}
