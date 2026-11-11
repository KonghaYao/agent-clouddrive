// Package s3original is a production original-content store backed by a private
// S3-compatible bucket (RustFS). Committed records, content-addressed blobs and
// child indexes live in the bucket; only in-flight upload chunks touch the
// local filesystem.
//
// The package implements process-wide synchronization only. It does not claim
// multi-instance CAS: deployments must ensure a single writer process for a
// space, or serialize mutations above this adapter.
package s3original

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

type Config struct {
	Endpoint, Region, Bucket, Prefix, AccessKey, SecretKey, SessionToken string
	ForcePathStyle                                                       bool
	Instance                                                             string // value used in ports.ResourceRef.Instance
	TempDir                                                              string // local in-flight chunks
	MaxUploadChunkBytes                                                  int64
	Client                                                               *http.Client
	Now                                                                  func() time.Time
}

type revision struct {
	ID         string    `json:"id"`
	ETag       string    `json:"etag"`
	Blob       string    `json:"blob"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modified_at"`
}

type record struct {
	ID         string     `json:"id"`
	SpaceID    string     `json:"space_id"`
	ParentID   string     `json:"parent_id,omitempty"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	ETag       string     `json:"etag,omitempty"`
	Size       int64      `json:"size"`
	ModifiedAt time.Time  `json:"modified_at"`
	Current    string     `json:"current_revision,omitempty"`
	Revisions  []revision `json:"revisions,omitempty"`
}

type childEntry struct {
	ID string `json:"id"`
}

type Store struct {
	cfg    Config
	prefix string
	client *s3Client
	mu     sync.Mutex
}

var _ ports.OriginalStore = (*Store)(nil)
var _ ports.UploadStreamer = (*Store)(nil)

func New(cfg Config) (*Store, error) {
	prefix, e := normalizePrefix(cfg.Prefix)
	if e != nil {
		return nil, e
	}
	tempDir, e := normalizeTempDir(cfg.TempDir)
	if e != nil {
		return nil, e
	}
	if cfg.Region == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, ports.ErrInvalid
	}
	if strings.ContainsAny(cfg.Bucket, "/\\\x00\r\n") || cfg.Bucket == "." || cfg.Bucket == ".." {
		return nil, ports.ErrInvalid
	}
	if cfg.Instance == "" {
		cfg.Instance = "s3"
	}
	if cfg.MaxUploadChunkBytes <= 0 {
		cfg.MaxUploadChunkBytes = 100 << 20
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.Prefix = prefix
	cfg.TempDir = tempDir
	client, e := newS3Client(cfg)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(cfg.TempDir, 0o700); e != nil {
		return nil, e
	}
	return &Store{cfg: cfg, prefix: prefix, client: client}, nil
}

func normalizePrefix(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "originals/", nil
	}
	raw = strings.Trim(raw, "/")
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, "\\\x00\r\n") {
		return "", ports.ErrInvalid
	}
	for _, part := range strings.Split(raw, "/") {
		if part == "" || part == "." || part == ".." {
			return "", ports.ErrInvalid
		}
	}
	return raw + "/", nil
}

func normalizeTempDir(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = filepath.Join(os.TempDir(), "clouddrive-s3original")
	}
	if !filepath.IsAbs(raw) {
		return "", ports.ErrInvalid
	}
	clean := filepath.Clean(raw)
	if clean == string(filepath.Separator) {
		return "", ports.ErrInvalid
	}
	return clean, nil
}

func safeName(value string) bool {
	if value == "" || len(value) > 255 || value == "." || value == ".." || strings.ContainsAny(value, "/\\\x00\r\n") {
		return false
	}
	return true
}

func safeSegment(value string) bool {
	if value == "" || len(value) > 128 || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func randomID() (string, error) {
	b := make([]byte, 16)
	if _, e := io.ReadFull(rand.Reader, b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}

func blobName(etag string) string { return "blob-" + etag }

func validBlobName(name string) bool {
	if !strings.HasPrefix(name, "blob-") || len(name) != len("blob-")+sha256.Size*2 {
		return false
	}
	_, e := hex.DecodeString(strings.TrimPrefix(name, "blob-"))
	return e == nil
}

func (s *Store) now() time.Time { return s.cfg.Now().UTC() }

func (s *Store) key(parts ...string) string { return s.prefix + strings.Join(parts, "/") }
func (s *Store) metaKey(space, id string) string {
	return s.key("spaces", space, "meta", id+".json")
}
func (s *Store) blobKey(space, blob string) string {
	return s.key("spaces", space, "blobs", blob)
}
func (s *Store) childKey(space, parent, name string) string {
	sum := sha256.Sum256([]byte(name))
	return s.key("spaces", space, "children", parent, hex.EncodeToString(sum[:])+".json")
}

func (s *Store) ensureSpace(space string) error {
	if !safeSegment(space) {
		return ports.ErrInvalid
	}
	return nil
}

func (s *Store) load(ctx context.Context, space, id string) (record, error) {
	var r record
	b, e := s.client.getBytes(ctx, s.metaKey(space, id), 4<<20)
	if errors.Is(e, ports.ErrNotFound) {
		return r, ports.ErrNotFound
	}
	if errors.Is(e, ports.ErrLimit) {
		return r, ports.ErrIntegrity
	}
	if e != nil {
		return r, e
	}
	if json.Unmarshal(b, &r) != nil || r.ID != id || r.SpaceID != space || !safeSegment(r.ID) || !safeSegment(r.SpaceID) {
		return r, ports.ErrIntegrity
	}
	return r, nil
}

func (s *Store) save(ctx context.Context, r record) error {
	b, e := json.Marshal(r)
	if e != nil {
		return e
	}
	return s.client.putBytes(ctx, s.metaKey(r.SpaceID, r.ID), b, "application/json")
}

func (s *Store) ensureRoot(ctx context.Context, space string) (record, error) {
	if e := s.ensureSpace(space); e != nil {
		return record{}, e
	}
	r, e := s.load(ctx, space, "root")
	if e == nil {
		if r.Kind != "directory" {
			return record{}, ports.ErrIntegrity
		}
		return r, nil
	}
	if !errors.Is(e, ports.ErrNotFound) {
		return record{}, e
	}
	r = record{ID: "root", SpaceID: space, Name: "", Kind: "directory", ModifiedAt: s.now()}
	return r, s.save(ctx, r)
}

func (s *Store) itemRef(space, id string) ports.ResourceRef {
	return ports.ResourceRef{Instance: s.cfg.Instance, SpaceID: space, ResourceID: id}
}

func (s *Store) relativePath(ctx context.Context, space, id string) string {
	parts := []string{}
	// Bound the walk so corrupt cyclic metadata cannot hang a request.
	for depth := 0; id != "" && id != "root" && depth < 1024; depth++ {
		r, e := s.load(ctx, space, id)
		if e != nil {
			break
		}
		parts = append([]string{r.Name}, parts...)
		id = r.ParentID
	}
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

func (s *Store) metadata(ctx context.Context, r record) ports.OriginalMetadata {
	return ports.OriginalMetadata{
		ResourceRef:  s.itemRef(r.SpaceID, r.ID),
		RelativePath: s.relativePath(ctx, r.SpaceID, r.ID),
		Name:         r.Name,
		ETag:         r.ETag,
		Size:         r.Size,
		IsDirectory:  r.Kind == "directory",
		ModifiedAt:   r.ModifiedAt,
	}
}

// ResolvePersonalSpace fails closed. The v2 organization path supplies the
// space explicitly; deriving one from a credential would invent authority.
func (s *Store) ResolvePersonalSpace(context.Context, ports.Credential) (ports.PersonalSpace, error) {
	return ports.PersonalSpace{}, ports.ErrUnverified
}

func (s *Store) Stat(ctx context.Context, ref ports.ResourceRef, _ ports.Credential) (ports.OriginalMetadata, error) {
	if !safeSegment(ref.SpaceID) || !safeSegment(ref.ResourceID) {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.load(ctx, ref.SpaceID, ref.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	return s.metadata(ctx, r), nil
}

func (s *Store) OpenRevision(ctx context.Context, ref ports.RevisionRef, br *ports.ByteRange, _ ports.Credential) (ports.Content, error) {
	if !safeSegment(ref.SpaceID) || !safeSegment(ref.ResourceID) {
		return ports.Content{}, ports.ErrInvalid
	}
	s.mu.Lock()
	r, e := s.load(ctx, ref.SpaceID, ref.ResourceID)
	s.mu.Unlock()
	if e != nil {
		return ports.Content{}, e
	}
	if r.Kind != "file" {
		return ports.Content{}, ports.ErrInvalid
	}
	var chosen *revision
	for i := range r.Revisions {
		if r.Revisions[i].ID == ref.RevisionID || (ref.RevisionID == "" && r.Revisions[i].ID == r.Current) {
			chosen = &r.Revisions[i]
			break
		}
	}
	if chosen == nil {
		return ports.Content{}, ports.ErrNotFound
	}
	if ref.ETag != "" && ref.ETag != chosen.ETag {
		return ports.Content{}, ports.ErrIntegrity
	}
	if !validBlobName(chosen.Blob) || chosen.Size < 0 {
		return ports.Content{}, ports.ErrIntegrity
	}
	size := chosen.Size
	var req *ports.ByteRange
	var end int64 = -1
	if br != nil {
		if br.Start < 0 || br.Start >= size || (br.End >= 0 && br.End < br.Start) {
			return ports.Content{}, ports.ErrInvalid
		}
		end = br.End
		if end < 0 || end >= size {
			end = size - 1
		}
		req = &ports.ByteRange{Start: br.Start, End: end}
	}
	resp, e := s.client.get(ctx, s.blobKey(r.SpaceID, chosen.Blob), req)
	if e != nil {
		return ports.Content{}, e
	}
	out := ports.Content{Body: resp.Body, Size: size, TotalSize: size, ETag: chosen.ETag, ContentType: "application/octet-stream", StatusCode: http.StatusOK}
	if req == nil {
		if resp.StatusCode != http.StatusOK || resp.ContentLength != size {
			resp.Body.Close()
			return ports.Content{}, ports.ErrIntegrity
		}
		return out, nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return ports.Content{}, ports.ErrIntegrity
	}
	want := end - req.Start + 1
	start, gotEnd, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != req.Start || gotEnd != end || total != size || resp.ContentLength != want {
		resp.Body.Close()
		return ports.Content{}, ports.ErrIntegrity
	}
	out.Size = want
	out.TotalSize = total
	out.ContentRange = rangeHeader(req.Start, end, size)
	out.StatusCode = http.StatusPartialContent
	return out, nil
}

func parseContentRange(value string) (start, end, total int64, ok bool) {
	n, e := fmt.Sscanf(value, "bytes %d-%d/%d", &start, &end, &total)
	return start, end, total, n == 3 && e == nil
}

func rangeHeader(start, end, total int64) string {
	return "bytes " + fmt.Sprint(start) + "-" + fmt.Sprint(end) + "/" + fmt.Sprint(total)
}

func (s *Store) Revisions(ctx context.Context, ref ports.ResourceRef, _ ports.Credential) ([]ports.NativeRevision, error) {
	if !safeSegment(ref.SpaceID) || !safeSegment(ref.ResourceID) {
		return nil, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.load(ctx, ref.SpaceID, ref.ResourceID)
	if e != nil {
		return nil, e
	}
	out := make([]ports.NativeRevision, 0, len(r.Revisions))
	for _, rev := range r.Revisions {
		out = append(out, ports.NativeRevision{ID: rev.ID, ETag: rev.ETag, Size: rev.Size, ModifiedAt: rev.ModifiedAt})
	}
	return out, nil
}

type uploadLocator struct {
	space, op, tmpPath string
}

func (s *Store) uploadPath(space, op string) string {
	return filepath.Join(s.cfg.TempDir, "spaces", space, op)
}

func (s *Store) parseUpload(raw string) (uploadLocator, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 3 || parts[0] != "s3original" || !safeSegment(parts[1]) || !safeSegment(parts[2]) {
		return uploadLocator{}, ports.ErrInvalid
	}
	return uploadLocator{space: parts[1], op: parts[2], tmpPath: s.uploadPath(parts[1], parts[2])}, nil
}

func (s *Store) CreateUpload(ctx context.Context, in ports.UploadRequest) (ports.UploadInfo, error) {
	if in.OperationID == "" || !safeSegment(in.OperationID) || !safeSegment(in.SpaceID) || !safeSegment(in.ParentResourceID) || !safeName(in.Name) || in.Size < 0 {
		return ports.UploadInfo{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, e := s.ensureRoot(ctx, in.SpaceID); e != nil {
		return ports.UploadInfo{}, e
	}
	parent, e := s.load(ctx, in.SpaceID, in.ParentResourceID)
	if e != nil {
		return ports.UploadInfo{}, e
	}
	if parent.Kind != "directory" {
		return ports.UploadInfo{}, ports.ErrInvalid
	}
	if in.ExistingResourceID != "" {
		existing, e := s.load(ctx, in.SpaceID, in.ExistingResourceID)
		if e != nil {
			return ports.UploadInfo{}, e
		}
		if in.ExpectedETag == "" || existing.ETag != in.ExpectedETag {
			return ports.UploadInfo{}, ports.ErrConflict
		}
	} else if child, e := s.child(ctx, in.SpaceID, in.ParentResourceID, in.Name); e == nil && child.ID != "" {
		return ports.UploadInfo{}, ports.ErrConflict
	} else if !errors.Is(e, ports.ErrNotFound) {
		return ports.UploadInfo{}, e
	}
	if e = os.MkdirAll(filepath.Dir(s.uploadPath(in.SpaceID, in.OperationID)), 0o700); e != nil {
		return ports.UploadInfo{}, e
	}
	f, e := os.OpenFile(s.uploadPath(in.SpaceID, in.OperationID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if e != nil {
		if errors.Is(e, os.ErrExist) {
			return ports.UploadInfo{}, ports.ErrConflict
		}
		return ports.UploadInfo{}, e
	}
	f.Close()
	return ports.UploadInfo{
		NativeURL:   "s3original:" + in.SpaceID + ":" + in.OperationID,
		OperationID: in.OperationID,
		Length:      in.Size,
		ExpiresAt:   s.now().Add(24 * time.Hour),
	}, nil
}

func (s *Store) child(ctx context.Context, space, parent, name string) (record, error) {
	b, e := s.client.getBytes(ctx, s.childKey(space, parent, name), 64<<10)
	if errors.Is(e, ports.ErrNotFound) {
		return record{}, ports.ErrNotFound
	}
	if errors.Is(e, ports.ErrLimit) {
		return record{}, ports.ErrIntegrity
	}
	if e != nil {
		return record{}, e
	}
	var entry childEntry
	if json.Unmarshal(b, &entry) != nil || !safeSegment(entry.ID) {
		return record{}, ports.ErrIntegrity
	}
	r, e := s.load(ctx, space, entry.ID)
	if e != nil {
		return record{}, e
	}
	// The record is authoritative. A stale index left behind by an interrupted
	// move must not resurrect the old location; it simply resolves as absent.
	if r.ParentID != parent || r.Name != name {
		return record{}, ports.ErrNotFound
	}
	return r, nil
}

func (s *Store) putChild(ctx context.Context, space, parent, name, id string) error {
	b, e := json.Marshal(childEntry{ID: id})
	if e != nil {
		return e
	}
	return s.client.putBytes(ctx, s.childKey(space, parent, name), b, "application/json")
}

func (s *Store) deleteChild(ctx context.Context, space, parent, name string) error {
	return s.client.delete(ctx, s.childKey(space, parent, name))
}

func (s *Store) StatUpload(_ context.Context, in ports.UploadInfo, _ ports.Credential) (ports.UploadStatus, error) {
	u, e := s.parseUpload(in.NativeURL)
	if e != nil || in.Length < 0 {
		return ports.UploadStatus{}, ports.ErrInvalid
	}
	info, e := os.Stat(u.tmpPath)
	if errors.Is(e, os.ErrNotExist) {
		return ports.UploadStatus{}, ports.ErrNotFound
	}
	if e != nil {
		return ports.UploadStatus{}, e
	}
	if info.Size() > in.Length {
		return ports.UploadStatus{}, ports.ErrIntegrity
	}
	return ports.UploadStatus{Offset: info.Size(), Length: in.Length, Complete: info.Size() == in.Length, ExpiresAt: s.now().Add(24 * time.Hour)}, nil
}

func (s *Store) StreamUpload(_ context.Context, in ports.UploadInfo, offset int64, body io.Reader, length int64, _ ports.Credential) (ports.UploadStatus, error) {
	u, e := s.parseUpload(in.NativeURL)
	if e != nil || length < 0 || length > s.cfg.MaxUploadChunkBytes || offset < 0 || body == nil {
		return ports.UploadStatus{}, ports.ErrInvalid
	}
	f, e := os.OpenFile(u.tmpPath, os.O_RDWR, 0)
	if e != nil {
		if errors.Is(e, os.ErrNotExist) {
			return ports.UploadStatus{}, ports.ErrNotFound
		}
		return ports.UploadStatus{}, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return ports.UploadStatus{}, e
	}
	if info.Size() != offset || offset+length > in.Length {
		return ports.UploadStatus{}, ports.ErrConflict
	}
	if _, e = f.Seek(offset, io.SeekStart); e != nil {
		return ports.UploadStatus{}, e
	}
	written, e := io.CopyN(f, body, length)
	if e != nil {
		return ports.UploadStatus{}, ports.ErrUnavailable
	}
	if written != length || f.Sync() != nil {
		return ports.UploadStatus{}, ports.ErrUnavailable
	}
	next, e := f.Stat()
	if e != nil {
		return ports.UploadStatus{}, e
	}
	return ports.UploadStatus{Offset: next.Size(), Length: in.Length, Complete: next.Size() == in.Length, ExpiresAt: s.now().Add(24 * time.Hour)}, nil
}

func (s *Store) Reconcile(ctx context.Context, in ports.ReconcileRequest) (ports.ReconcileResult, error) {
	out := ports.ReconcileResult{State: "outcome_unknown"}
	if !in.TransferCompleted {
		status, e := s.StatUpload(ctx, in.Upload, in.Credential)
		if e != nil {
			out.Reason = "transfer_status_unavailable"
			return out, e
		}
		if !status.Complete {
			out.Reason = "transfer_incomplete"
			return out, nil
		}
	}
	u, e := s.parseUpload(in.Upload.NativeURL)
	if e != nil {
		return out, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, e = s.ensureRoot(ctx, u.space); e != nil {
		return out, e
	}
	info, e := os.Stat(u.tmpPath)
	if e != nil {
		return out, e
	}
	if info.Size() != in.ExpectedSize {
		out.Reason = "size_mismatch"
		return out, nil
	}
	blob, etag, e := s.storeBlob(ctx, u.space, u.tmpPath, info.Size())
	if e != nil {
		return out, e
	}
	rev := revision{ID: "etag:" + etag, ETag: etag, Blob: blob, Size: info.Size(), ModifiedAt: s.now()}
	var r record
	if in.Target.ResourceID != "" {
		if !safeSegment(in.Target.ResourceID) {
			return out, ports.ErrInvalid
		}
		r, e = s.load(ctx, u.space, in.Target.ResourceID)
		if e != nil {
			return out, e
		}
		if in.ExpectedETag != "" && r.ETag != in.ExpectedETag {
			out.Reason = "etag_mismatch"
			return out, nil
		}
	} else {
		if !safeSegment(in.TargetParent.ResourceID) || !safeName(in.TargetName) {
			return out, ports.ErrInvalid
		}
		parent, e := s.load(ctx, u.space, in.TargetParent.ResourceID)
		if e != nil {
			return out, e
		}
		if parent.Kind != "directory" {
			return out, ports.ErrInvalid
		}
		if existing, e := s.child(ctx, u.space, in.TargetParent.ResourceID, in.TargetName); e == nil {
			if existing.ID != in.Target.ResourceID {
				return out, ports.ErrConflict
			}
		} else if !errors.Is(e, ports.ErrNotFound) {
			return out, e
		}
		id, e := randomID()
		if e != nil {
			return out, e
		}
		r = record{ID: id, SpaceID: u.space, ParentID: in.TargetParent.ResourceID, Name: in.TargetName, Kind: "file"}
	}
	r.ETag, r.Size, r.ModifiedAt, r.Current = etag, info.Size(), s.now(), rev.ID
	r.Revisions = append(r.Revisions, rev)
	// Record first, index second. A missing index is recoverable by the next
	// mutation; an index pointing at a nonexistent record is not.
	if e = s.save(ctx, r); e != nil {
		return out, e
	}
	if e = s.putChild(ctx, r.SpaceID, r.ParentID, r.Name, r.ID); e != nil {
		return out, e
	}
	_ = os.Remove(u.tmpPath)
	out.State = "remote_confirmed"
	out.Metadata = s.metadata(ctx, r)
	out.Revision = ports.RevisionRef{ResourceRef: s.itemRef(r.SpaceID, r.ID), RevisionID: rev.ID, ETag: etag}
	return out, nil
}

func (s *Store) storeBlob(ctx context.Context, space, source string, size int64) (string, string, error) {
	f, e := os.Open(source)
	if e != nil {
		return "", "", e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.CopyBuffer(h, f, make([]byte, 32<<10))
	if e != nil {
		return "", "", e
	}
	if n != size {
		// The temp file changed between Stat and hashing: an upload is still in
		// flight or was replaced. Do not commit an ambiguous revision.
		return "", "", ports.ErrConflict
	}
	etag := hex.EncodeToString(h.Sum(nil))
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		return "", "", e
	}
	blob := blobName(etag)
	if e = s.client.putFile(ctx, s.blobKey(space, blob), f, n, etag, "application/octet-stream"); e != nil {
		return "", "", e
	}
	return blob, etag, nil
}

func (s *Store) CreateDirectory(ctx context.Context, in ports.DirectoryRequest) (ports.OriginalMetadata, error) {
	if !safeSegment(in.Parent.SpaceID) || !safeSegment(in.Parent.ResourceID) || !safeName(in.Name) {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, e := s.ensureRoot(ctx, in.Parent.SpaceID); e != nil {
		return ports.OriginalMetadata{}, e
	}
	parent, e := s.load(ctx, in.Parent.SpaceID, in.Parent.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	if parent.Kind != "directory" {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	if existing, e := s.child(ctx, in.Parent.SpaceID, in.Parent.ResourceID, in.Name); e == nil && existing.ID != "" {
		return ports.OriginalMetadata{}, ports.ErrConflict
	} else if e != nil && !errors.Is(e, ports.ErrNotFound) {
		return ports.OriginalMetadata{}, e
	}
	id, e := randomID()
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	r := record{ID: id, SpaceID: in.Parent.SpaceID, ParentID: in.Parent.ResourceID, Name: in.Name, Kind: "directory", ModifiedAt: s.now()}
	if e = s.save(ctx, r); e != nil {
		return ports.OriginalMetadata{}, e
	}
	if e = s.putChild(ctx, r.SpaceID, r.ParentID, r.Name, r.ID); e != nil {
		return ports.OriginalMetadata{}, e
	}
	return s.metadata(ctx, r), nil
}

func (s *Store) Move(ctx context.Context, in ports.MoveRequest) (ports.OriginalMetadata, error) {
	if !safeSegment(in.Source.SpaceID) || !safeSegment(in.Source.ResourceID) || !safeSegment(in.DestinationParent.SpaceID) || !safeSegment(in.DestinationParent.ResourceID) || !safeName(in.Name) {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	if in.Source.SpaceID != in.DestinationParent.SpaceID {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.load(ctx, in.Source.SpaceID, in.Source.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	if in.ExpectedETag != "" && r.ETag != in.ExpectedETag {
		return ports.OriginalMetadata{}, ports.ErrConflict
	}
	parent, e := s.load(ctx, in.DestinationParent.SpaceID, in.DestinationParent.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	if parent.Kind != "directory" {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	if existing, e := s.child(ctx, in.DestinationParent.SpaceID, in.DestinationParent.ResourceID, in.Name); e == nil && existing.ID != r.ID {
		return ports.OriginalMetadata{}, ports.ErrConflict
	} else if e != nil && !errors.Is(e, ports.ErrNotFound) {
		return ports.OriginalMetadata{}, e
	}
	oldParent, oldName := r.ParentID, r.Name
	r.ParentID, r.Name, r.ModifiedAt = in.DestinationParent.ResourceID, in.Name, s.now()
	if e = s.save(ctx, r); e != nil {
		return ports.OriginalMetadata{}, e
	}
	if e = s.putChild(ctx, r.SpaceID, r.ParentID, r.Name, r.ID); e != nil {
		return ports.OriginalMetadata{}, e
	}
	if oldParent != r.ParentID || oldName != r.Name {
		// Best-effort consistency: child() treats a stale index as absent, so a
		// failure here cannot resurrect the old location. Retrying the move is
		// idempotent.
		if e = s.deleteChild(ctx, r.SpaceID, oldParent, oldName); e != nil {
			return ports.OriginalMetadata{}, e
		}
	}
	return s.metadata(ctx, r), nil
}
