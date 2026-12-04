package acdmcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testAuth(t *testing.T, actor, token string) *acdauth.Authenticator {
	t.Helper()
	raw := fmt.Sprintf(`{"actors":[{"id":%q,"tokens":[%q],"create_space":true}]}`, actor, token)
	path := filepath.Join(t.TempDir(), "actors.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := acdauth.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

func randomID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func postMCP(t *testing.T, h http.Handler, token string, body []byte) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, rec.Body.Bytes()
}

func rpcCall(t *testing.T, method string, params any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

type toolEnvelope struct {
	Result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error any `json:"error"`
}

func callTool(t *testing.T, h http.Handler, token, name string, args map[string]any) toolEnvelope {
	t.Helper()
	rec, raw := postMCP(t, h, token, rpcCall(t, "tools/call", map[string]any{"name": name, "arguments": args}))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, raw)
	}
	var envelope toolEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("MCP response is not JSON: %v %q", err, raw)
	}
	if envelope.Error != nil {
		t.Fatalf("JSON-RPC error: %+v", envelope.Error)
	}
	return envelope
}

func errorCodeFromText(t *testing.T, text string) string {
	t.Helper()
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("tool error is not JSON: %v %q", err, text)
	}
	if payload.Message == "" {
		t.Fatalf("tool error has no message: %q", text)
	}
	return payload.Code
}

func TestToolSchemaErrorsAreJSON(t *testing.T) {
	auth := testAuth(t, "alice", "test-token-0123456789")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Handler(nil, auth, logger)

	cases := []struct {
		name string
		args map[string]any
	}{
		{"wrong type", map[string]any{"space_id": "s", "limit": "bad"}},
		{"unknown argument", map[string]any{"space_id": "s", "unknown_argument": true}},
		{"missing space_id", map[string]any{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envelope := callTool(t, h, "test-token-0123456789", "entry_list", tc.args)
			if !envelope.Result.IsError {
				t.Fatalf("expected isError=true: %+v", envelope.Result)
			}
			if len(envelope.Result.Content) == 0 {
				t.Fatal("error result has no content")
			}
			if code := errorCodeFromText(t, envelope.Result.Content[0].Text); code != "invalid_input" {
				t.Fatalf("code = %q, want invalid_input (%q)", code, envelope.Result.Content[0].Text)
			}
		})
	}
}

func TestMCPRejectsInvalidUTF8Body(t *testing.T) {
	auth := testAuth(t, "alice", "test-token-0123456789")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Handler(nil, auth, logger)

	body := []byte("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"entry_list\",\"arguments\":{\"space_id\":\"bad\xff\"}}}")
	rec, raw := postMCP(t, h, "test-token-0123456789", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("HTTP %d, want 400: %s", rec.Code, raw)
	}
	var envelope struct {
		JSONRPC string `json:"jsonrpc"`
		ID      any    `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("response is not JSON: %v %q", err, raw)
	}
	if envelope.JSONRPC != "2.0" || envelope.ID != nil || envelope.Error.Code != -32700 ||
		envelope.Error.Message != "request body is not valid UTF-8" {
		t.Fatalf("unexpected JSON-RPC error: %s", raw)
	}
}

func TestMCPAcceptsBodiesAboveFourMiB(t *testing.T) {
	auth := testAuth(t, "alice", "test-token-0123456789")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Handler(nil, auth, logger)

	pad := strings.Repeat("x", 5<<20)
	body := rpcCall(t, "tools/list", map[string]any{"_meta": map[string]any{"pad": pad}})
	if len(body) <= 4<<20 || len(body) > 8<<20 {
		t.Fatalf("test body is %d bytes, want between 4 MiB and 8 MiB", len(body))
	}
	rec, raw := postMCP(t, h, "test-token-0123456789", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200: %s", rec.Code, truncate(raw))
	}
	var envelope struct {
		Result struct {
			Tools []any `json:"tools"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if envelope.Error != nil || len(envelope.Result.Tools) == 0 {
		t.Fatalf("tools/list failed: %s", truncate(raw))
	}
}

func TestMCPDomainErrorsStayJSON(t *testing.T) {
	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ACD_TEST_DATABASE_URL to run the PostgreSQL integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := core.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := core.New(pool, blobs)
	actorID := "mcp-" + randomID(t)
	token := "mcp-token-" + randomID(t)
	p := core.Principal{ID: actorID, CreateSpace: true}
	space, err := store.CreateSpace(ctx, p, core.SpaceInput{
		RequestID: "mcp-space-" + randomID(t), Name: "mcp integration", Mode: "free",
	})
	if err != nil {
		t.Fatal(err)
	}
	auth := testAuth(t, actorID, token)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Handler(store, auth, logger)

	// A real domain error keeps its original code.
	envelope := callTool(t, h, token, "entry_list", map[string]any{"space_id": randomID(t)})
	if !envelope.Result.IsError || len(envelope.Result.Content) == 0 {
		t.Fatalf("expected domain error: %+v", envelope.Result)
	}
	if code := errorCodeFromText(t, envelope.Result.Content[0].Text); code != "not_found" {
		t.Fatalf("code = %q, want not_found", code)
	}
	// The same call against the real space succeeds.
	envelope = callTool(t, h, token, "entry_list", map[string]any{"space_id": space.ID})
	if envelope.Result.IsError {
		t.Fatalf("entry_list failed: %+v", envelope.Result)
	}
}

func truncate(raw []byte) string {
	const max = 512
	if len(raw) > max {
		return string(raw[:max]) + "..."
	}
	return string(raw)
}
