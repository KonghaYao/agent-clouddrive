package librarymcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
)

type fake struct{ core.Service }

func (fake) Tree(_ context.Context, a core.Actor) (core.Tree, error) {
	return core.Tree{Folders: []string{a.Space, a.ID}}, nil
}
func (fake) Write(_ context.Context, a core.Actor, w core.WriteInput) (core.Version, error) {
	if w.ArtifactID == "broken" {
		return core.Version{}, errors.New("private database detail")
	}
	return core.Version{Author: a.ID, Path: w.Path, ArtifactID: w.ArtifactID, Hash: string(w.Data)}, nil
}

func TestStatelessCalls(t *testing.T) {
	h := New(map[string]core.Actor{"A": {Space: "alpha", ID: "alice", Write: true}, "B": {Space: "beta", ID: "bob"}}, fake{})
	call := func(t *testing.T, key, name, args string) (bool, string) {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
		r := httptest.NewRequest("POST", "http://localhost/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Mcp-Session-Id", "same-session")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if key == "unknown" {
			if w.Code != 401 {
				t.Fatal(w.Code)
			}
			return false, ""
		}
		var resp struct {
			Result *struct {
				IsError bool `json:"isError"`
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Result == nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return resp.Result.IsError, w.Body.String()
	}
	call(t, "unknown", "library_tree", "{}")
	for i := range 16 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			key, want, other := "A", "alice", "beta"
			if i%2 == 1 {
				key, want, other = "B", "bob", "alpha"
			}
			failed, body := call(t, key, "library_tree", "{}")
			if failed || !strings.Contains(body, want) || strings.Contains(body, other) {
				t.Fatal(body)
			}
		})
	}
	for _, tc := range []struct {
		key, args, want string
		fail            bool
	}{
		{"A", `{"path":"/docs/a","request_id":"r","text":"hello"}`, "hello", false},
		{"A", `{"path":"/docs/a","request_id":"r","artifact_id":"art"}`, "art", false},
		{"A", `{"path":"/docs/a","request_id":"r","text":"","artifact_id":"art"}`, "invalid", true},
		{"B", `{"path":"/docs/a","request_id":"r","text":"hello"}`, "forbidden", true},
		{"A", `{"path":"/docs/a","request_id":"r","artifact_id":"broken"}`, "operation failed", true},
	} {
		failed, body := call(t, tc.key, "library_write", tc.args)
		if failed != tc.fail || !strings.Contains(body, tc.want) || strings.Contains(body, "private database detail") {
			t.Fatal(body)
		}
	}
}
