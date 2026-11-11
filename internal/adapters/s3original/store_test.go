package s3original

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// fakeS3 is a path-style object store sufficient for the adapter layout. It
// validates the signed payload hash and Authorization presence, but does not
// verify the SigV4 signature itself (the opt-in integration test covers real
// servers).
type fakeS3 struct {
	bucket    string
	accessKey string
	serverURL string

	mu      sync.Mutex
	objects map[string][]byte
	deny    bool
}

func newFakeS3(t *testing.T, bucket, accessKey string) *fakeS3 {
	t.Helper()
	f := &fakeS3{bucket: bucket, accessKey: accessKey, objects: map[string][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.serverURL = srv.URL
	return f
}

func (f *fakeS3) setDeny(deny bool) {
	f.mu.Lock()
	f.deny = deny
	f.mu.Unlock()
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.serveHTTP(w, r)
}

func (f *fakeS3) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	deny := f.deny
	f.mu.Unlock()
	if deny {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+f.accessKey+"/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	prefix := "/" + f.bucket + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, prefix)
	if key == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPut:
		body, e := io.ReadAll(r.Body)
		if e != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(body)
		if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.objects[key] = body
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		f.mu.Lock()
		data, ok := f.objects[key]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if spec := r.Header.Get("Range"); spec != "" {
			start, end, ok := parseFakeRange(spec, int64(len(data)))
			if !ok {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			part := data[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(part)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodDelete:
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func parseFakeRange(spec string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(spec, "bytes=") {
		return 0, 0, false
	}
	parts := strings.SplitN(strings.TrimPrefix(spec, "bytes="), "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return 0, 0, false
	}
	start, e := strconv.ParseInt(parts[0], 10, 64)
	if e != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if parts[1] != "" {
		end, e = strconv.ParseInt(parts[1], 10, 64)
		if e != nil || end < start {
			return 0, 0, false
		}
		if end >= size {
			end = size - 1
		}
	}
	return start, end, true
}

func (f *fakeS3) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[key]
	return append([]byte(nil), b...), ok
}

func (f *fakeS3) remove(key string) {
	f.mu.Lock()
	delete(f.objects, key)
	f.mu.Unlock()
}

func newTestStore(t *testing.T, f *fakeS3, prefix string) *Store {
	t.Helper()
	s, e := New(Config{
		Endpoint:       f.serverURL,
		Region:         "us-east-1",
		Bucket:         f.bucket,
		Prefix:         prefix,
		AccessKey:      f.accessKey,
		SecretKey:      "test-secret-not-real",
		ForcePathStyle: true,
		Instance:       "s3-test",
		TempDir:        t.TempDir(),
	})
	if e != nil {
		t.Fatalf("new store: %v", e)
	}
	return s
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func mustObject(t *testing.T, f *fakeS3, key string) []byte {
	t.Helper()
	b, ok := f.object(key)
	if !ok {
		t.Fatalf("missing object %q", key)
	}
	return b
}

func mustNotExist(t *testing.T, f *fakeS3, key string) {
	t.Helper()
	if _, ok := f.object(key); ok {
		t.Fatalf("object %q must not exist", key)
	}
}

func TestStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "drive", "AKID")
	st := newTestStore(t, f, "originals/")
	space := "space1"
	root := ports.ResourceRef{Instance: "s3-test", SpaceID: space, ResourceID: "root"}
	cred := ports.Credential{AccessToken: "unused"}
	data := []byte("hello s3 original")

	info, e := st.CreateUpload(ctx, ports.UploadRequest{
		OperationID: "op-1", SpaceID: space, ParentResourceID: "root", Name: "note.txt", Size: int64(len(data)),
	})
	if e != nil {
		t.Fatalf("create upload: %v", e)
	}
	if info.OperationID != "op-1" || info.Length != int64(len(data)) || info.NativeURL == "" {
		t.Fatalf("unexpected upload info %+v", info)
	}
	tmp, e := st.parseUpload(info.NativeURL)
	if e != nil {
		t.Fatalf("parse upload: %v", e)
	}
	if _, e = os.Stat(tmp.tmpPath); e != nil {
		t.Fatalf("temp upload was not reserved: %v", e)
	}

	first := int64(6)
	status, e := st.StreamUpload(ctx, info, 0, bytes.NewReader(data[:first]), first, cred)
	if e != nil || status.Offset != first || status.Complete {
		t.Fatalf("first chunk: %+v %v", status, e)
	}
	// An out-of-order offset must fail before writing anything.
	if _, e = st.StreamUpload(ctx, info, first+3, bytes.NewReader(data[first:]), int64(len(data))-first-3, cred); !errors.Is(e, ports.ErrConflict) {
		t.Fatalf("out-of-order chunk: got %v, want ErrConflict", e)
	}
	status, e = st.StreamUpload(ctx, info, first, bytes.NewReader(data[first:]), int64(len(data))-first, cred)
	if e != nil || status.Offset != int64(len(data)) || !status.Complete {
		t.Fatalf("second chunk: %+v %v", status, e)
	}
	statUpload, e := st.StatUpload(ctx, info, cred)
	if e != nil || !statUpload.Complete || statUpload.Offset != int64(len(data)) {
		t.Fatalf("stat upload: %+v %v", statUpload, e)
	}

	result, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            info,
		TargetParent:      root,
		TargetName:        "note.txt",
		ExpectedSize:      int64(len(data)),
		Credential:        cred,
	})
	if e != nil {
		t.Fatalf("reconcile: %v", e)
	}
	wantETag := shaHex(data)
	if result.State != "remote_confirmed" || result.Revision.ETag != wantETag || result.Revision.RevisionID != "etag:"+wantETag {
		t.Fatalf("unexpected reconcile result %+v", result)
	}
	if result.Metadata.Name != "note.txt" || result.Metadata.Size != int64(len(data)) || result.Metadata.RelativePath != "/note.txt" || result.Metadata.IsDirectory {
		t.Fatalf("unexpected metadata %+v", result.Metadata)
	}
	if _, e = os.Stat(tmp.tmpPath); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("temp upload must be removed after reconcile: %v", e)
	}

	// Exact layout: record, content-addressed blob, child index.
	metaKey := "originals/spaces/" + space + "/meta/" + result.Metadata.ResourceID + ".json"
	blobKey := "originals/spaces/" + space + "/blobs/blob-" + wantETag
	var stored record
	if e = json.Unmarshal(mustObject(t, f, metaKey), &stored); e != nil {
		t.Fatalf("record json: %v", e)
	}
	if stored.ID != result.Metadata.ResourceID || stored.SpaceID != space || stored.ParentID != "root" || stored.Name != "note.txt" || stored.Current != "etag:"+wantETag || len(stored.Revisions) != 1 {
		t.Fatalf("unexpected stored record %+v", stored)
	}
	if string(mustObject(t, f, blobKey)) != string(data) {
		t.Fatal("blob content mismatch")
	}
	childKey := "originals/spaces/" + space + "/children/root/" + shaHex([]byte("note.txt")) + ".json"
	if got := string(mustObject(t, f, childKey)); got != `{"id":"`+result.Metadata.ResourceID+`"}` {
		t.Fatalf("child index %q", got)
	}

	stat, e := st.Stat(ctx, result.Metadata.ResourceRef, cred)
	if e != nil || stat.ETag != wantETag || stat.Size != int64(len(data)) || stat.Name != "note.txt" || stat.IsDirectory {
		t.Fatalf("stat: %+v %v", stat, e)
	}

	content, e := st.OpenRevision(ctx, result.Revision, nil, cred)
	if e != nil {
		t.Fatalf("open full: %v", e)
	}
	body, readErr := io.ReadAll(content.Body)
	_ = content.Body.Close()
	if readErr != nil || !bytes.Equal(body, data) {
		t.Fatalf("full body %q %v", body, readErr)
	}
	if content.StatusCode != http.StatusOK || content.Size != int64(len(data)) || content.TotalSize != int64(len(data)) || content.ETag != wantETag {
		t.Fatalf("full content metadata %+v", content)
	}

	content, e = st.OpenRevision(ctx, result.Revision, &ports.ByteRange{Start: 6, End: -1}, cred)
	if e != nil {
		t.Fatalf("open range: %v", e)
	}
	body, readErr = io.ReadAll(content.Body)
	_ = content.Body.Close()
	if readErr != nil || !bytes.Equal(body, data[6:]) {
		t.Fatalf("range body %q %v", body, readErr)
	}
	wantRange := fmt.Sprintf("bytes 6-%d/%d", len(data)-1, len(data))
	if content.StatusCode != http.StatusPartialContent || content.ContentRange != wantRange || content.Size != int64(len(data)-6) || content.TotalSize != int64(len(data)) {
		t.Fatalf("range metadata %+v", content)
	}

	content, e = st.OpenRevision(ctx, result.Revision, &ports.ByteRange{Start: 2, End: 5}, cred)
	if e != nil {
		t.Fatalf("open bounded range: %v", e)
	}
	body, readErr = io.ReadAll(content.Body)
	_ = content.Body.Close()
	if readErr != nil || !bytes.Equal(body, data[2:6]) || content.ContentRange != fmt.Sprintf("bytes 2-5/%d", len(data)) || content.Size != 4 {
		t.Fatalf("bounded range %q %+v %v", body, content, readErr)
	}

	if _, e = st.OpenRevision(ctx, result.Revision, &ports.ByteRange{Start: int64(len(data)), End: -1}, cred); !errors.Is(e, ports.ErrInvalid) {
		t.Fatalf("range at EOF: got %v, want ErrInvalid", e)
	}
	// Exercise the wire-level 416 mapping rather than only the local guard.
	if _, e = st.client.get(ctx, blobKey, &ports.ByteRange{Start: int64(len(data)) + 5, End: -1}); !errors.Is(e, ports.ErrInvalid) {
		t.Fatalf("S3 416 mapping: got %v, want ErrInvalid", e)
	}
	badETag := result.Revision
	badETag.ETag = "not-the-etag"
	if _, e = st.OpenRevision(ctx, badETag, nil, cred); !errors.Is(e, ports.ErrIntegrity) {
		t.Fatalf("etag mismatch: got %v, want ErrIntegrity", e)
	}
	unknownRevision := result.Revision
	unknownRevision.RevisionID = "etag:missing"
	if _, e = st.OpenRevision(ctx, unknownRevision, nil, cred); !errors.Is(e, ports.ErrNotFound) {
		t.Fatalf("unknown revision: got %v, want ErrNotFound", e)
	}

	revisions, e := st.Revisions(ctx, result.Metadata.ResourceRef, cred)
	if e != nil || len(revisions) != 1 || revisions[0].ID != "etag:"+wantETag || revisions[0].Size != int64(len(data)) {
		t.Fatalf("revisions: %+v %v", revisions, e)
	}

	// Duplicate name and duplicate operation reservation are conflicts.
	if _, e = st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-dup", SpaceID: space, ParentResourceID: "root", Name: "note.txt", Size: 1}); !errors.Is(e, ports.ErrConflict) {
		t.Fatalf("duplicate name: got %v, want ErrConflict", e)
	}
	if _, e = st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-reserved", SpaceID: space, ParentResourceID: "root", Name: "reserved.txt", Size: 1}); e != nil {
		t.Fatalf("reserve operation: %v", e)
	}
	if _, e = st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-reserved", SpaceID: space, ParentResourceID: "root", Name: "reserved2.txt", Size: 1}); !errors.Is(e, ports.ErrConflict) {
		t.Fatalf("duplicate operation: got %v, want ErrConflict", e)
	}

	dir, e := st.CreateDirectory(ctx, ports.DirectoryRequest{Parent: root, Name: "docs"})
	if e != nil || !dir.IsDirectory || dir.RelativePath != "/docs" {
		t.Fatalf("create directory: %+v %v", dir, e)
	}
	if _, e = st.CreateDirectory(ctx, ports.DirectoryRequest{Parent: root, Name: "docs"}); !errors.Is(e, ports.ErrConflict) {
		t.Fatalf("duplicate directory: got %v, want ErrConflict", e)
	}
	if _, e = st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-doc-name", SpaceID: space, ParentResourceID: "root", Name: "docs", Size: 1}); !errors.Is(e, ports.ErrConflict) {
		t.Fatalf("file over directory name: got %v, want ErrConflict", e)
	}

	moved, e := st.Move(ctx, ports.MoveRequest{
		Source: result.Metadata.ResourceRef, DestinationParent: dir.ResourceRef, Name: "renamed.txt", ExpectedETag: result.Metadata.ETag,
	})
	if e != nil || moved.RelativePath != "/docs/renamed.txt" || moved.Name != "renamed.txt" || moved.ETag != wantETag {
		t.Fatalf("move: %+v %v", moved, e)
	}
	mustNotExist(t, f, childKey)
	if got := string(mustObject(t, f, st.childKey(space, dir.ResourceID, "renamed.txt"))); got != `{"id":"`+moved.ResourceID+`"}` {
		t.Fatalf("moved child index %q", got)
	}
	if got, e := st.child(ctx, space, dir.ResourceID, "renamed.txt"); e != nil || got.ID != moved.ResourceID {
		t.Fatalf("child lookup: %+v %v", got, e)
	}
	if _, e = st.child(ctx, space, "root", "renamed.txt"); !errors.Is(e, ports.ErrNotFound) {
		t.Fatalf("stale child location: got %v, want ErrNotFound", e)
	}
	// Moving onto the same destination is idempotent.
	if _, e = st.Move(ctx, ports.MoveRequest{Source: moved.ResourceRef, DestinationParent: dir.ResourceRef, Name: "renamed.txt", ExpectedETag: moved.ETag}); e != nil {
		t.Fatalf("idempotent move: %v", e)
	}
	if _, e = st.Move(ctx, ports.MoveRequest{Source: moved.ResourceRef, DestinationParent: root, Name: "renamed.txt", ExpectedETag: "stale"}); !errors.Is(e, ports.ErrConflict) {
		t.Fatalf("move etag mismatch: got %v, want ErrConflict", e)
	}

	// A different file cannot be reconciled onto an existing name.
	blocked, e := st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-blocked", SpaceID: space, ParentResourceID: dir.ResourceID, Name: "other.txt", Size: 3})
	if e != nil {
		t.Fatalf("create blocked upload: %v", e)
	}
	if _, e = st.StreamUpload(ctx, blocked, 0, strings.NewReader("abc"), 3, cred); e != nil {
		t.Fatalf("stream blocked upload: %v", e)
	}
	if conflict, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            blocked,
		TargetParent:      dir.ResourceRef,
		TargetName:        "renamed.txt",
		ExpectedSize:      3,
		Credential:        cred,
	}); !errors.Is(e, ports.ErrConflict) || conflict.State != "outcome_unknown" {
		t.Fatalf("reconcile duplicate name: %+v %v", conflict, e)
	}

	// Incomplete transfer reports unknown rather than committing.
	partial, e := st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-partial", SpaceID: space, ParentResourceID: "root", Name: "partial.txt", Size: 10})
	if e != nil {
		t.Fatalf("create partial: %v", e)
	}
	if _, e = st.StreamUpload(ctx, partial, 0, strings.NewReader("abc"), 3, cred); e != nil {
		t.Fatalf("stream partial: %v", e)
	}
	unknown, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: false,
		Upload:            partial,
		TargetParent:      root,
		TargetName:        "partial.txt",
		ExpectedSize:      10,
		Credential:        cred,
	})
	if e != nil || unknown.State != "outcome_unknown" || unknown.Reason != "transfer_incomplete" {
		t.Fatalf("incomplete reconcile: %+v %v", unknown, e)
	}
	if _, e = st.StreamUpload(ctx, partial, 3, strings.NewReader("defghij"), 7, cred); e != nil {
		t.Fatalf("complete partial: %v", e)
	}
	confirmed, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            partial,
		TargetParent:      root,
		TargetName:        "partial.txt",
		ExpectedSize:      10,
		Credential:        cred,
	})
	if e != nil || confirmed.State != "remote_confirmed" || confirmed.Metadata.RelativePath != "/partial.txt" {
		t.Fatalf("reconcile partial: %+v %v", confirmed, e)
	}

	// Updating an existing target appends a revision and keeps old content.
	upd, e := st.CreateUpload(ctx, ports.UploadRequest{
		OperationID: "op-update", SpaceID: space, ParentResourceID: dir.ResourceID,
		Name: "renamed.txt", Size: 4, ExistingResourceID: moved.ResourceID, ExpectedETag: moved.ETag,
	})
	if e != nil {
		t.Fatalf("create update: %v", e)
	}
	if _, e = st.StreamUpload(ctx, upd, 0, strings.NewReader("new!"), 4, cred); e != nil {
		t.Fatalf("stream update: %v", e)
	}
	updated, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            upd,
		Target:            moved.ResourceRef,
		TargetParent:      dir.ResourceRef,
		TargetName:        "renamed.txt",
		ExpectedSize:      4,
		ExpectedETag:      moved.ETag,
		Credential:        cred,
	})
	if e != nil || updated.State != "remote_confirmed" || updated.Metadata.Size != 4 || updated.Revision.ETag != shaHex([]byte("new!")) || updated.Metadata.Name != "renamed.txt" {
		t.Fatalf("reconcile update: %+v %v", updated, e)
	}
	revisions, e = st.Revisions(ctx, moved.ResourceRef, cred)
	if e != nil || len(revisions) != 2 || revisions[1].ID != updated.Revision.RevisionID {
		t.Fatalf("updated revisions: %+v %v", revisions, e)
	}
	old, e := st.OpenRevision(ctx, result.Revision, nil, cred)
	if e != nil {
		t.Fatalf("open old revision: %v", e)
	}
	body, readErr = io.ReadAll(old.Body)
	_ = old.Body.Close()
	if readErr != nil || !bytes.Equal(body, data) {
		t.Fatalf("old revision content %q %v", body, readErr)
	}
	latest, e := st.OpenRevision(ctx, ports.RevisionRef{ResourceRef: moved.ResourceRef}, nil, cred)
	if e != nil {
		t.Fatalf("open current revision: %v", e)
	}
	body, readErr = io.ReadAll(latest.Body)
	_ = latest.Body.Close()
	if readErr != nil || string(body) != "new!" {
		t.Fatalf("current revision content %q %v", body, readErr)
	}

	// Stale conditional update reports a mismatch without committing.
	stale, e := st.CreateUpload(ctx, ports.UploadRequest{
		OperationID: "op-stale", SpaceID: space, ParentResourceID: dir.ResourceID,
		Name: "renamed.txt", Size: 2, ExistingResourceID: moved.ResourceID, ExpectedETag: updated.Revision.ETag,
	})
	if e != nil {
		t.Fatalf("create stale: %v", e)
	}
	if _, e = st.StreamUpload(ctx, stale, 0, strings.NewReader("no"), 2, cred); e != nil {
		t.Fatalf("stream stale: %v", e)
	}
	mismatch, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            stale,
		Target:            moved.ResourceRef,
		ExpectedSize:      2,
		ExpectedETag:      "outdated",
		Credential:        cred,
	})
	if e != nil || mismatch.State != "outcome_unknown" || mismatch.Reason != "etag_mismatch" {
		t.Fatalf("stale reconcile: %+v %v", mismatch, e)
	}
	revisions, e = st.Revisions(ctx, moved.ResourceRef, cred)
	if e != nil || len(revisions) != 2 {
		t.Fatalf("stale update must not append a revision: %+v %v", revisions, e)
	}

	// Missing objects map to ErrNotFound and denied requests to ErrUnauthorized.
	f.remove(st.blobKey(space, blobName(wantETag)))
	if _, e = st.OpenRevision(ctx, result.Revision, nil, cred); !errors.Is(e, ports.ErrNotFound) {
		t.Fatalf("missing blob: got %v, want ErrNotFound", e)
	}
	if _, e = st.Stat(ctx, ports.ResourceRef{Instance: "s3-test", SpaceID: space, ResourceID: "missing"}, cred); !errors.Is(e, ports.ErrNotFound) {
		t.Fatalf("missing record: got %v, want ErrNotFound", e)
	}
	f.setDeny(true)
	if _, e = st.Stat(ctx, moved.ResourceRef, cred); !errors.Is(e, ports.ErrUnauthorized) {
		t.Fatalf("denied request: got %v, want ErrUnauthorized", e)
	}
	f.setDeny(false)

	if _, e = st.ResolvePersonalSpace(ctx, cred); !errors.Is(e, ports.ErrUnverified) {
		t.Fatalf("personal space must fail closed: got %v, want ErrUnverified", e)
	}
}

func TestNewValidationAndDefaults(t *testing.T) {
	f := newFakeS3(t, "drive", "AKID")
	base := Config{
		Endpoint: f.serverURL, Region: "us-east-1", Bucket: "drive",
		AccessKey: "AKID", SecretKey: "secret", ForcePathStyle: true,
		TempDir: t.TempDir(),
	}
	if _, e := New(base); e != nil {
		t.Fatalf("valid config rejected: %v", e)
	}
	store, e := New(base)
	if e != nil {
		t.Fatal(e)
	}
	if store.prefix != "originals/" || store.cfg.MaxUploadChunkBytes != 100<<20 || store.cfg.Instance != "s3" {
		t.Fatalf("unexpected defaults prefix=%q chunk=%d instance=%q", store.prefix, store.cfg.MaxUploadChunkBytes, store.cfg.Instance)
	}

	bad := []struct {
		name string
		edit func(*Config)
	}{
		{"relative endpoint", func(c *Config) { c.Endpoint = "/s3" }},
		{"ftp endpoint", func(c *Config) { c.Endpoint = "ftp://example.test" }},
		{"missing region", func(c *Config) { c.Region = "" }},
		{"missing bucket", func(c *Config) { c.Bucket = "" }},
		{"bucket traversal", func(c *Config) { c.Bucket = "../x" }},
		{"missing access key", func(c *Config) { c.AccessKey = "" }},
		{"missing secret", func(c *Config) { c.SecretKey = "" }},
		{"relative temp dir", func(c *Config) { c.TempDir = "tmp" }},
		{"prefix traversal", func(c *Config) { c.Prefix = "../escape" }},
		{"prefix empty segment", func(c *Config) { c.Prefix = "a//b" }},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if _, e := New(cfg); !errors.Is(e, ports.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", e)
			}
		})
	}
}

func TestS3ErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusNotFound, ports.ErrNotFound},
		{http.StatusConflict, ports.ErrConflict},
		{http.StatusPreconditionFailed, ports.ErrConflict},
		{http.StatusUnauthorized, ports.ErrUnauthorized},
		{http.StatusForbidden, ports.ErrUnauthorized},
		{http.StatusRequestedRangeNotSatisfiable, ports.ErrInvalid},
		{http.StatusInternalServerError, ports.ErrUnavailable},
		{http.StatusServiceUnavailable, ports.ErrUnavailable},
	}
	for _, tc := range cases {
		resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("ignored"))}
		err := s3Error(resp, http.MethodGet)
		if !errors.Is(err, tc.want) {
			t.Fatalf("status %d: got %v, want %v", tc.status, err, tc.want)
		}
		var dep *ports.DependencyError
		if !errors.As(err, &dep) || dep.Status != tc.status || dep.Dependency != "original_s3" {
			t.Fatalf("status %d: not a dependency error: %#v", tc.status, err)
		}
	}
}

func TestZeroByteUpload(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "drive", "AKID")
	st := newTestStore(t, f, "originals/")
	cred := ports.Credential{}
	info, e := st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-empty", SpaceID: "space1", ParentResourceID: "root", Name: "empty.bin", Size: 0})
	if e != nil {
		t.Fatalf("create: %v", e)
	}
	status, e := st.StatUpload(ctx, info, cred)
	if e != nil || !status.Complete || status.Offset != 0 {
		t.Fatalf("empty upload status: %+v %v", status, e)
	}
	result, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            info,
		TargetParent:      ports.ResourceRef{Instance: "s3-test", SpaceID: "space1", ResourceID: "root"},
		TargetName:        "empty.bin",
		ExpectedSize:      0,
		Credential:        cred,
	})
	if e != nil || result.State != "remote_confirmed" || result.Metadata.Size != 0 || result.Revision.ETag != shaHex(nil) {
		t.Fatalf("empty reconcile: %+v %v", result, e)
	}
	content, e := st.OpenRevision(ctx, result.Revision, nil, cred)
	if e != nil {
		t.Fatalf("open empty: %v", e)
	}
	body, readErr := io.ReadAll(content.Body)
	_ = content.Body.Close()
	if readErr != nil || len(body) != 0 || content.StatusCode != http.StatusOK || content.Size != 0 || content.TotalSize != 0 {
		t.Fatalf("empty content %q %+v %v", body, content, readErr)
	}
	if _, e = st.OpenRevision(ctx, result.Revision, &ports.ByteRange{Start: 0, End: -1}, cred); !errors.Is(e, ports.ErrInvalid) {
		t.Fatalf("range on empty file: got %v, want ErrInvalid", e)
	}
}

func TestStreamUploadChunkLimit(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t, "drive", "AKID")
	st := newTestStore(t, f, "originals/")
	st.cfg.MaxUploadChunkBytes = 4
	cred := ports.Credential{}
	info, e := st.CreateUpload(ctx, ports.UploadRequest{OperationID: "op-limit", SpaceID: "space1", ParentResourceID: "root", Name: "big.bin", Size: 8})
	if e != nil {
		t.Fatalf("create: %v", e)
	}
	if _, e = st.StreamUpload(ctx, info, 0, bytes.NewReader([]byte("12345")), 5, cred); !errors.Is(e, ports.ErrInvalid) {
		t.Fatalf("oversized chunk: got %v, want ErrInvalid", e)
	}
	if _, e = st.StreamUpload(ctx, info, 0, nil, 0, cred); !errors.Is(e, ports.ErrInvalid) {
		t.Fatalf("nil body: got %v, want ErrInvalid", e)
	}
}
