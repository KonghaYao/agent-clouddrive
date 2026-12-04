// Package acceptance exercises the delivered ACD V2 behaviour as an external
// consumer. Every test runs against a real PostgreSQL database and a real
// filesystem blob store; none of them mock the database or the protocol.
package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5/pgxpool"
)

type testEnv struct {
	pool  *pgxpool.Pool
	store *core.Store
	blobs core.Blobs
	dir   string
}

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("BLOCKED: ACD_TEST_DATABASE_URL is required for acceptance tests")
	}
	return dsn
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	return newEnvWithBlobs(t, nil)
}

func newEnvWithBlobs(t *testing.T, wrap func(core.Blobs) core.Blobs) *testEnv {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := core.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bs, err := blob.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	var blobs core.Blobs = bs
	if wrap != nil {
		blobs = wrap(bs)
	}
	return &testEnv{pool: pool, store: core.New(pool, blobs), blobs: blobs, dir: dir}
}

func randHex(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

// actor returns a fresh identity with service-level create_space permission.
func (e *testEnv) actor(t *testing.T) core.Principal {
	t.Helper()
	return core.Principal{ID: "acc-" + randHex(t), CreateSpace: true}
}

func (e *testEnv) space(t *testing.T, p core.Principal, mode string, folders ...string) core.Space {
	t.Helper()
	space, err := e.store.CreateSpace(context.Background(), p, core.SpaceInput{
		RequestID: "space-" + randHex(t), Name: "acceptance " + mode, Mode: mode, Folders: folders,
	})
	if err != nil {
		t.Fatalf("create space: %v", err)
	}
	return space
}

func (e *testEnv) grant(t *testing.T, spaceID, actorID string, role core.Role) {
	t.Helper()
	if err := e.store.GrantRole(context.Background(), spaceID, actorID, role); err != nil {
		t.Fatalf("grant %s: %v", role, err)
	}
}

func (e *testEnv) write(t *testing.T, p core.Principal, spaceID, requestID, path string, data []byte) core.WriteResult {
	t.Helper()
	out, err := e.store.Write(context.Background(), p, spaceID, core.WriteInput{
		RequestID: requestID, Path: path, Data: data, HasData: true,
	})
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return out
}

func (e *testEnv) writeMeta(t *testing.T, p core.Principal, spaceID, requestID, path string, data []byte, meta map[string]any) core.WriteResult {
	t.Helper()
	out, err := e.store.Write(context.Background(), p, spaceID, core.WriteInput{
		RequestID: requestID, Path: path, Data: data, HasData: true, Metadata: meta,
	})
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return out
}

func (e *testEnv) update(t *testing.T, p core.Principal, spaceID, requestID, fileID, baseVersion string, data []byte) core.WriteResult {
	t.Helper()
	out, err := e.store.Write(context.Background(), p, spaceID, core.WriteInput{
		RequestID: requestID, FileID: fileID, BaseVersion: baseVersion, Data: data, HasData: true,
	})
	if err != nil {
		t.Fatalf("update %s: %v", fileID, err)
	}
	return out
}

func (e *testEnv) read(t *testing.T, p core.Principal, spaceID, versionID string) []byte {
	t.Helper()
	_, data, err := e.store.ReadVersion(context.Background(), p, spaceID, versionID)
	if err != nil {
		t.Fatalf("read version: %v", err)
	}
	return data
}

func (e *testEnv) file(t *testing.T, p core.Principal, spaceID, fileID string) core.File {
	t.Helper()
	f, err := e.store.GetFile(context.Background(), p, spaceID, fileID)
	if err != nil {
		t.Fatalf("get file: %v", err)
	}
	return f
}

func (e *testEnv) versions(t *testing.T, p core.Principal, spaceID, fileID string) core.VersionPage {
	t.Helper()
	page, err := e.store.ListVersions(context.Background(), p, spaceID, fileID, core.ListOptions{Limit: 200})
	if err != nil {
		t.Fatalf("list versions: %v", err)
	}
	return page
}

func assertCode(t *testing.T, err error, want string, context string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected %s, got success", context, want)
	}
	if got := core.Code(err); got != want {
		t.Fatalf("%s: expected %s, got %s (%v)", context, want, got, err)
	}
}

func mustBytes(t *testing.T, got, want []byte, context string) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: bytes differ (got %d bytes, want %d)", context, len(got), len(want))
	}
}

// ---- HTTP/MCP helpers -----------------------------------------------------

func (e *testEnv) writeActorsFile(t *testing.T, actors map[string]string) string {
	t.Helper()
	type actor struct {
		ID          string   `json:"id"`
		Tokens      []string `json:"tokens"`
		CreateSpace bool     `json:"create_space"`
	}
	var body struct {
		Actors []actor `json:"actors"`
	}
	for id, token := range actors {
		body.Actors = append(body.Actors, actor{ID: id, Tokens: []string{token}, CreateSpace: true})
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "actors.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func doJSON(t *testing.T, method, url, token string, body any) (int, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := readAll(resp)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func doRaw(t *testing.T, method, url, token string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := readAll(resp)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw, resp.Header
}

func readAll(resp *http.Response) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

func decodeJSON(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", truncate(string(raw)), err)
	}
}

func truncate(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

func containsAny(s string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
