package acceptance

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdhttp"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdmcp"
)

// A15: the same store through REST and MCP, with identical ids, bytes and errors.
func TestA15ProtocolParity(t *testing.T) {
	e := newEnv(t)
	aliceID := "acc-alice-" + randHex(t)
	bobID := "acc-bob-" + randHex(t)
	aliceToken := "alice-" + randHex(t)
	bobToken := "bob-" + randHex(t)
	auth, err := acdauth.Load(e.writeActorsFile(t, map[string]string{
		aliceID: aliceToken, bobID: bobToken,
	}))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(discardWriter{}, nil))
	mcpHandler := acdmcp.Handler(e.store, auth, logger)
	srv := httptest.NewServer(acdhttp.New(e.store, auth, logger, mcpHandler).Handler())
	t.Cleanup(srv.Close)
	base := srv.URL

	// REST creates the space and the first version.
	status, raw := doJSON(t, "POST", base+"/v2/spaces", aliceToken, map[string]any{
		"request_id": "a15-space", "name": "parity", "mode": "free",
	})
	if status != 201 {
		t.Fatalf("REST create space: %d %s", status, raw)
	}
	var space struct {
		ID string `json:"id"`
	}
	decodeJSON(t, raw, &space)

	status, raw = doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", aliceToken, map[string]any{
		"request_id": "a15-rest-v1", "path": "/rest.md", "data_base64": b64([]byte("rest v1")),
	})
	if status != 201 {
		t.Fatalf("REST write: %d %s", status, raw)
	}
	var restV1 coreWriteResult
	decodeJSON(t, raw, &restV1)

	// MCP initializes, lists exactly the generic tool set, and sees REST data.
	if init := mcpCall(t, base, aliceToken, "initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "acceptance", "version": "1.0"},
	}); init["serverInfo"] == nil {
		t.Fatalf("MCP initialize: %+v", init)
	}
	tools := mcpCall(t, base, aliceToken, "tools/list", map[string]any{})
	toolList, _ := tools["tools"].([]any)
	names := map[string]bool{}
	for _, item := range toolList {
		tool, _ := item.(map[string]any)
		names[fmt.Sprint(tool["name"])] = true
	}
	wantTools := []string{"space_list", "space_get", "entry_list", "entry_resolve", "folder_create",
		"folder_move", "folder_delete", "file_write", "file_get", "file_update", "file_delete",
		"version_list", "version_read", "file_search", "grant_list", "grant_set", "grant_revoke"}
	if len(names) != len(wantTools) {
		t.Fatalf("MCP exposed %d tools: %v", len(names), names)
	}
	for _, name := range wantTools {
		if !names[name] {
			t.Fatalf("MCP tool missing: %s", name)
		}
	}

	// MCP creates a file that REST reads with the same ids and bytes.
	isErr, created, text := mcpTool(t, base, aliceToken, "file_write", map[string]any{
		"space_id": space.ID, "request_id": "a15-mcp-v1", "path": "/mcp.md", "text": "mcp v1",
	})
	if isErr {
		t.Fatalf("MCP write: %s", text)
	}
	fileID := fmt.Sprint(created["file_id"])
	versionID := fmt.Sprint(created["version_id"])
	hash := fmt.Sprint(created["hash"])
	status, content, header := doRaw(t, "GET", base+"/v2/spaces/"+space.ID+"/versions/"+versionID+"/content", aliceToken)
	if status != 200 || string(content) != "mcp v1" || strings.Contains(header.Get("Content-Type"), "application/json") {
		t.Fatalf("REST content: %d %q %s", status, content, header.Get("Content-Type"))
	}
	status, raw = doJSON(t, "GET", base+"/v2/spaces/"+space.ID+"/files/"+fileID, aliceToken, nil)
	if status != 200 {
		t.Fatalf("REST get file: %d %s", status, raw)
	}
	var restFile struct {
		Head struct {
			ID   string `json:"id"`
			Hash string `json:"hash"`
		} `json:"head"`
	}
	decodeJSON(t, raw, &restFile)
	if restFile.Head.ID != versionID || restFile.Head.Hash != hash {
		t.Fatalf("REST/MCP head mismatch: %+v vs %s/%s", restFile.Head, versionID, hash)
	}

	// REST appends v2; MCP reads the pinned version.
	status, raw = doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", aliceToken, map[string]any{
		"request_id": "a15-rest-v2", "file_id": fileID, "base_version": versionID,
		"data_base64": b64([]byte("rest v2")),
	})
	if status != 200 {
		t.Fatalf("REST update: %d %s", status, raw)
	}
	var restV2 coreWriteResult
	decodeJSON(t, raw, &restV2)
	isErr, read, text := mcpTool(t, base, aliceToken, "version_read", map[string]any{
		"space_id": space.ID, "version_id": restV2.VersionID,
	})
	if isErr {
		t.Fatalf("MCP read: %s", text)
	}
	if fmt.Sprint(read["text"]) != "rest v2" {
		t.Fatalf("MCP read text: %+v", read)
	}
	version, _ := read["version"].(map[string]any)
	if fmt.Sprint(version["id"]) != restV2.VersionID || fmt.Sprint(version["hash"]) != restV2.Hash {
		t.Fatalf("MCP version: %+v", version)
	}

	// MCP appends v3; REST reads it.
	isErr, updated, text := mcpTool(t, base, aliceToken, "file_write", map[string]any{
		"space_id": space.ID, "request_id": "a15-mcp-v3", "file_id": fileID,
		"base_version": restV2.VersionID, "text": "mcp v3",
	})
	if isErr {
		t.Fatalf("MCP update: %s", text)
	}
	status, content, _ = doRaw(t, "GET", base+"/v2/spaces/"+space.ID+"/versions/"+fmt.Sprint(updated["version_id"])+"/content", aliceToken)
	if status != 200 || string(content) != "mcp v3" {
		t.Fatalf("REST after MCP update: %d %q", status, content)
	}

	// Interleaved concurrent writes through both protocols stay consistent.
	if status, raw := doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/folders", aliceToken, map[string]any{"path": "/parity"}); status != 201 {
		t.Fatalf("parity folder: %d %s", status, raw)
	}
	const writers = 8
	errs := make([]error, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			path := fmt.Sprintf("/parity/%02d.md", i)
			if i%2 == 0 {
				code, _ := doJSON(t, "POST", base+"/v2/spaces/"+space.ID+"/writes", aliceToken, map[string]any{
					"request_id": "a15-parity-" + fmt.Sprint(i), "path": path,
					"data_base64": b64([]byte("parity body " + fmt.Sprint(i))),
				})
				if code != 201 {
					errs[i] = fmt.Errorf("REST %d", code)
				}
			} else {
				bad, out, msg := mcpTool(t, base, aliceToken, "file_write", map[string]any{
					"space_id": space.ID, "request_id": "a15-parity-" + fmt.Sprint(i), "path": path,
					"text": "parity body " + fmt.Sprint(i),
				})
				if bad {
					errs[i] = fmt.Errorf("MCP %s", msg)
				}
				_ = out
			}
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	status, raw = doJSON(t, "GET", base+"/v2/spaces/"+space.ID+"/search?q=parity&limit=50", aliceToken, nil)
	if status != 200 {
		t.Fatalf("REST search: %d %s", status, raw)
	}
	var restHits struct {
		Hits []struct {
			FileID string `json:"file_id"`
		} `json:"hits"`
	}
	decodeJSON(t, raw, &restHits)
	isErr, found, text := mcpTool(t, base, aliceToken, "file_search", map[string]any{
		"space_id": space.ID, "query": "parity", "limit": 50,
	})
	if isErr {
		t.Fatalf("MCP search: %s", text)
	}
	mcpHits, _ := found["hits"].([]any)
	if len(restHits.Hits) != writers || len(mcpHits) != writers {
		t.Fatalf("parity hits: REST=%d MCP=%d", len(restHits.Hits), len(mcpHits))
	}
	restIDs := map[string]bool{}
	for _, hit := range restHits.Hits {
		restIDs[hit.FileID] = true
	}
	for _, hit := range mcpHits {
		item, _ := hit.(map[string]any)
		if !restIDs[fmt.Sprint(item["file_id"])] {
			t.Fatalf("MCP returned a file REST did not: %+v", item)
		}
	}

	// Identity isolation and error-code parity.
	status, raw = doJSON(t, "GET", base+"/v2/spaces/"+space.ID, bobToken, nil)
	var problem struct {
		Error string `json:"error"`
	}
	decodeJSON(t, raw, &problem)
	if status != 404 || problem.Error != "not_found" {
		t.Fatalf("bob REST: %d %s", status, raw)
	}
	isErr, _, text = mcpTool(t, base, bobToken, "space_get", map[string]any{"space_id": space.ID})
	if !isErr || mcpErrorCode(t, text) != "not_found" {
		t.Fatalf("bob MCP: %v %s", isErr, text)
	}

	// A fixed space rejects root writes with the same code on both surfaces.
	status, raw = doJSON(t, "POST", base+"/v2/spaces", aliceToken, map[string]any{
		"request_id": "a15-fixed", "name": "fixed", "mode": "fixed", "folders": []string{"/Docs"},
	})
	if status != 201 {
		t.Fatalf("fixed space: %d %s", status, raw)
	}
	var fixed struct {
		ID string `json:"id"`
	}
	decodeJSON(t, raw, &fixed)
	status, raw = doJSON(t, "POST", base+"/v2/spaces/"+fixed.ID+"/writes", aliceToken, map[string]any{
		"request_id": "a15-root", "path": "/root.md", "data_base64": b64([]byte("x")),
	})
	decodeJSON(t, raw, &problem)
	if status != 403 || problem.Error != "forbidden" {
		t.Fatalf("REST forbidden: %d %s", status, raw)
	}
	isErr, _, text = mcpTool(t, base, aliceToken, "file_write", map[string]any{
		"space_id": fixed.ID, "request_id": "a15-root", "path": "/root.md", "text": "x",
	})
	if !isErr || mcpErrorCode(t, text) != "forbidden" {
		t.Fatalf("MCP forbidden: %v %s", isErr, text)
	}
	t.Logf("A15 space=%s restV1=%s restV2=%s mcpV3=%s parity=%d", space.ID, restV1.VersionID, restV2.VersionID, updated["version_id"], writers)
}

type coreWriteResult struct {
	FileID    string `json:"file_id"`
	VersionID string `json:"version_id"`
	Hash      string `json:"hash"`
	Seq       int64  `json:"seq"`
}

func mcpCall(t *testing.T, base, token, method string, params any) map[string]any {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", base+"/mcp", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, err := readAll(resp)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("MCP HTTP %d: %s", resp.StatusCode, truncate(string(payload)))
	}
	var envelope struct {
		Result map[string]any `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatalf("MCP JSON: %v %q", err, truncate(string(payload)))
	}
	if envelope.Error != nil {
		t.Fatalf("MCP %s failed: %+v", method, envelope.Error)
	}
	return envelope.Result
}

func mcpTool(t *testing.T, base, token, name string, args map[string]any) (bool, map[string]any, string) {
	t.Helper()
	result := mcpCall(t, base, token, "tools/call", map[string]any{"name": name, "arguments": args})
	isErr, _ := result["isError"].(bool)
	text := ""
	if content, ok := result["content"].([]any); ok && len(content) > 0 {
		first, _ := content[0].(map[string]any)
		text, _ = first["text"].(string)
	}
	structured, _ := result["structuredContent"].(map[string]any)
	return isErr, structured, text
}

func mcpErrorCode(t *testing.T, text string) string {
	t.Helper()
	var payload struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("MCP error payload %q: %v", text, err)
	}
	return payload.Code
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
