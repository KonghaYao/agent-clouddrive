// Package localoriginal is a loopback-only native store used by the local
// preview/e2e stack. It implements the same port as the oCIS adapter so the
// API, worker and browser flow can be exercised without exposing a production
// storage backend. Production deployments must leave it disabled.
package localoriginal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	Root                string
	Instance            string
	MaxUploadChunkBytes int64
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

type Store struct {
	cfg Config
	mu  sync.Mutex
}

var _ ports.OriginalStore = (*Store)(nil)
var _ ports.PersonalSpaceResolver = (*Store)(nil)
var _ ports.UploadStreamer = (*Store)(nil)

func New(cfg Config) (*Store, error) {
	if cfg.Root == "" || !filepath.IsAbs(cfg.Root) {
		return nil, ports.ErrInvalid
	}
	if cfg.Instance == "" {
		cfg.Instance = "local"
	}
	if cfg.MaxUploadChunkBytes <= 0 {
		cfg.MaxUploadChunkBytes = 100 << 20
	}
	if e := os.MkdirAll(cfg.Root, 0o700); e != nil {
		return nil, e
	}
	return &Store{cfg: cfg}, nil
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

// CredentialToken returns the deterministic local credential for a subject.
// It is not a bearer credential for any remote service.
func CredentialToken(issuer, subject string) string {
	sum := sha256.Sum256([]byte(issuer + "\x00" + subject))
	return "local-" + hex.EncodeToString(sum[:])[:24]
}

func (s *Store) spaceDir(space string) string { return filepath.Join(s.cfg.Root, "spaces", space) }
func (s *Store) metaDir(space string) string  { return filepath.Join(s.spaceDir(space), "meta") }
func (s *Store) blobDir(space string) string  { return filepath.Join(s.spaceDir(space), "blobs") }
func (s *Store) tmpDir(space string) string   { return filepath.Join(s.spaceDir(space), "tmp") }
func (s *Store) recordPath(space, id string) string {
	return filepath.Join(s.metaDir(space), id+".json")
}

func ensureSpace(root, space string) error {
	if !safeSegment(space) {
		return ports.ErrInvalid
	}
	for _, dir := range []string{
		filepath.Join(root, "spaces", space, "meta"),
		filepath.Join(root, "spaces", space, "blobs"),
		filepath.Join(root, "spaces", space, "tmp"),
	} {
		if e := os.MkdirAll(dir, 0o700); e != nil {
			return e
		}
	}
	return nil
}

func (s *Store) load(space, id string) (record, error) {
	var r record
	b, e := os.ReadFile(s.recordPath(space, id))
	if errors.Is(e, os.ErrNotExist) {
		return r, ports.ErrNotFound
	}
	if e != nil {
		return r, e
	}
	if json.Unmarshal(b, &r) != nil || r.ID != id || r.SpaceID != space || !safeSegment(r.ID) {
		return r, ports.ErrIntegrity
	}
	return r, nil
}

func (s *Store) save(r record) error {
	b, e := json.Marshal(r)
	if e != nil {
		return e
	}
	return writeAtomic(s.recordPath(r.SpaceID, r.ID), b)
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if e := os.WriteFile(tmp, data, 0o600); e != nil {
		return e
	}
	return os.Rename(tmp, path)
}

func randomID() (string, error) {
	b := make([]byte, 16)
	if _, e := io.ReadFull(rand.Reader, b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}

func (s *Store) ensureRoot(space string) (record, error) {
	if e := ensureSpace(s.cfg.Root, space); e != nil {
		return record{}, e
	}
	r, e := s.load(space, "root")
	if e == nil {
		if r.Kind != "directory" {
			return record{}, ports.ErrIntegrity
		}
		return r, nil
	}
	if !errors.Is(e, ports.ErrNotFound) {
		return record{}, e
	}
	r = record{ID: "root", SpaceID: space, Name: "", Kind: "directory", ModifiedAt: time.Now().UTC()}
	return r, s.save(r)
}

func (s *Store) itemRef(space, id string) ports.ResourceRef {
	return ports.ResourceRef{Instance: s.cfg.Instance, SpaceID: space, ResourceID: id}
}

func (s *Store) relativePath(space, id string) string {
	parts := []string{}
	for id != "" && id != "root" {
		r, e := s.load(space, id)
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

func (s *Store) metadata(r record) ports.OriginalMetadata {
	return ports.OriginalMetadata{
		ResourceRef:  s.itemRef(r.SpaceID, r.ID),
		RelativePath: s.relativePath(r.SpaceID, r.ID),
		Name:         r.Name,
		ETag:         r.ETag,
		Size:         r.Size,
		IsDirectory:  r.Kind == "directory",
		ModifiedAt:   r.ModifiedAt,
	}
}

func (s *Store) ResolvePersonalSpace(_ context.Context, cred ports.Credential) (ports.PersonalSpace, error) {
	space := strings.TrimPrefix(cred.AccessToken, "local-")
	if !strings.HasPrefix(cred.AccessToken, "local-") || !safeSegment(space) {
		return ports.PersonalSpace{}, ports.ErrUnauthorized
	}
	if _, e := s.ensureRoot(space); e != nil {
		return ports.PersonalSpace{}, e
	}
	return ports.PersonalSpace{SpaceID: space, RootResourceID: "root", Name: "Personal"}, nil
}

func (s *Store) Stat(_ context.Context, ref ports.ResourceRef, _ ports.Credential) (ports.OriginalMetadata, error) {
	if !safeSegment(ref.SpaceID) || !safeSegment(ref.ResourceID) {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.load(ref.SpaceID, ref.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	return s.metadata(r), nil
}

func (s *Store) OpenRevision(_ context.Context, ref ports.RevisionRef, br *ports.ByteRange, _ ports.Credential) (ports.Content, error) {
	if !safeSegment(ref.SpaceID) || !safeSegment(ref.ResourceID) {
		return ports.Content{}, ports.ErrInvalid
	}
	s.mu.Lock()
	r, e := s.load(ref.SpaceID, ref.ResourceID)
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
	f, e := os.Open(filepath.Join(s.blobDir(r.SpaceID), chosen.Blob))
	if e != nil {
		if errors.Is(e, os.ErrNotExist) {
			return ports.Content{}, ports.ErrNotFound
		}
		return ports.Content{}, e
	}
	size := chosen.Size
	out := ports.Content{Body: f, Size: size, TotalSize: size, ETag: chosen.ETag, ContentType: "application/octet-stream", StatusCode: http.StatusOK}
	if br != nil {
		if br.Start < 0 || br.Start >= size || (br.End >= 0 && br.End < br.Start) {
			f.Close()
			return ports.Content{}, ports.ErrInvalid
		}
		end := br.End
		if end < 0 || end >= size {
			end = size - 1
		}
		if _, e = f.Seek(br.Start, io.SeekStart); e != nil {
			f.Close()
			return ports.Content{}, e
		}
		out.Body = io.NopCloser(io.LimitReader(f, end-br.Start+1))
		out.Size = end - br.Start + 1
		out.ContentRange = rangeHeader(br.Start, end, size)
		out.StatusCode = http.StatusPartialContent
	}
	return out, nil
}

func rangeHeader(start, end, total int64) string {
	return "bytes " + itoa(start) + "-" + itoa(end) + "/" + itoa(total)
}
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func (s *Store) Revisions(_ context.Context, ref ports.ResourceRef, _ ports.Credential) ([]ports.NativeRevision, error) {
	if !safeSegment(ref.SpaceID) || !safeSegment(ref.ResourceID) {
		return nil, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.load(ref.SpaceID, ref.ResourceID)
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
	space   string
	op      string
	tmpPath string
}

func (s *Store) parseUpload(raw string) (uploadLocator, error) {
	parts := strings.Split(raw, ":")
	if len(parts) != 3 || parts[0] != "local" || !safeSegment(parts[1]) || !safeSegment(parts[2]) {
		return uploadLocator{}, ports.ErrInvalid
	}
	return uploadLocator{space: parts[1], op: parts[2], tmpPath: filepath.Join(s.tmpDir(parts[1]), parts[2])}, nil
}

func (s *Store) CreateUpload(_ context.Context, in ports.UploadRequest) (ports.UploadInfo, error) {
	if in.OperationID == "" || !safeSegment(in.OperationID) || !safeSegment(in.SpaceID) || !safeSegment(in.ParentResourceID) || !safeName(in.Name) || in.Size < 0 {
		return ports.UploadInfo{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, e := s.ensureRoot(in.SpaceID); e != nil {
		return ports.UploadInfo{}, e
	}
	parent, e := s.load(in.SpaceID, in.ParentResourceID)
	if e != nil {
		return ports.UploadInfo{}, e
	}
	if parent.Kind != "directory" {
		return ports.UploadInfo{}, ports.ErrInvalid
	}
	if in.ExistingResourceID != "" {
		existing, e := s.load(in.SpaceID, in.ExistingResourceID)
		if e != nil {
			return ports.UploadInfo{}, e
		}
		if in.ExpectedETag == "" || existing.ETag != in.ExpectedETag {
			return ports.UploadInfo{}, ports.ErrConflict
		}
	} else if child, e := s.child(in.SpaceID, in.ParentResourceID, in.Name); e == nil && child.ID != "" {
		return ports.UploadInfo{}, ports.ErrConflict
	} else if !errors.Is(e, ports.ErrNotFound) {
		return ports.UploadInfo{}, e
	}
	f, e := os.OpenFile(filepath.Join(s.tmpDir(in.SpaceID), in.OperationID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if e != nil {
		if errors.Is(e, os.ErrExist) {
			return ports.UploadInfo{}, ports.ErrConflict
		}
		return ports.UploadInfo{}, e
	}
	f.Close()
	return ports.UploadInfo{NativeURL: "local:" + in.SpaceID + ":" + in.OperationID, OperationID: in.OperationID, Length: in.Size, ExpiresAt: time.Now().Add(24 * time.Hour).UTC()}, nil
}

func (s *Store) child(space, parent, name string) (record, error) {
	dir := s.metaDir(space)
	entries, e := os.ReadDir(dir)
	if e != nil {
		return record{}, e
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		r, e := s.load(space, strings.TrimSuffix(entry.Name(), ".json"))
		if e != nil {
			continue
		}
		if r.ParentID == parent && r.Name == name {
			return r, nil
		}
	}
	return record{}, ports.ErrNotFound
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
	return ports.UploadStatus{Offset: info.Size(), Length: in.Length, Complete: info.Size() == in.Length, ExpiresAt: time.Now().Add(24 * time.Hour).UTC()}, nil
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
	return ports.UploadStatus{Offset: next.Size(), Length: in.Length, Complete: next.Size() == in.Length, ExpiresAt: time.Now().Add(24 * time.Hour).UTC()}, nil
}

func (s *Store) Reconcile(_ context.Context, in ports.ReconcileRequest) (ports.ReconcileResult, error) {
	out := ports.ReconcileResult{State: "outcome_unknown"}
	if !in.TransferCompleted {
		status, e := s.StatUpload(context.Background(), in.Upload, in.Credential)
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
	if _, e = s.ensureRoot(u.space); e != nil {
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
	blob, etag, e := storeBlob(s.blobDir(u.space), u.tmpPath)
	if e != nil {
		return out, e
	}
	rev := revision{ID: "etag:" + etag, ETag: etag, Blob: blob, Size: info.Size(), ModifiedAt: time.Now().UTC()}
	var r record
	if in.Target.ResourceID != "" {
		r, e = s.load(u.space, in.Target.ResourceID)
		if e != nil {
			return out, e
		}
		if in.ExpectedETag != "" && r.ETag != in.ExpectedETag {
			out.Reason = "etag_mismatch"
			return out, nil
		}
	} else {
		parent, e := s.load(u.space, in.TargetParent.ResourceID)
		if e != nil {
			return out, e
		}
		if parent.Kind != "directory" {
			return out, ports.ErrInvalid
		}
		if existing, e := s.child(u.space, in.TargetParent.ResourceID, in.TargetName); e == nil {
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
	r.ETag, r.Size, r.ModifiedAt, r.Current = etag, info.Size(), time.Now().UTC(), rev.ID
	r.Revisions = append(r.Revisions, rev)
	if e = s.save(r); e != nil {
		return out, e
	}
	_ = os.Remove(u.tmpPath)
	out.State = "remote_confirmed"
	out.Metadata = s.metadata(r)
	out.Revision = ports.RevisionRef{ResourceRef: s.itemRef(r.SpaceID, r.ID), RevisionID: rev.ID, ETag: etag}
	return out, nil
}

func storeBlob(dir, source string) (string, string, error) {
	f, e := os.Open(source)
	if e != nil {
		return "", "", e
	}
	defer f.Close()
	tmp, e := os.CreateTemp(dir, "blob-*")
	if e != nil {
		return "", "", e
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, e = io.Copy(io.MultiWriter(tmp, h), f); e != nil {
		tmp.Close()
		return "", "", e
	}
	if e = tmp.Sync(); e != nil {
		tmp.Close()
		return "", "", e
	}
	if e = tmp.Close(); e != nil {
		return "", "", e
	}
	etag := hex.EncodeToString(h.Sum(nil))
	name := "blob-" + etag
	if e = os.Rename(tmp.Name(), filepath.Join(dir, name)); e != nil {
		return "", "", e
	}
	return name, etag, nil
}

func (s *Store) CreateDirectory(_ context.Context, in ports.DirectoryRequest) (ports.OriginalMetadata, error) {
	if !safeSegment(in.Parent.SpaceID) || !safeSegment(in.Parent.ResourceID) || !safeName(in.Name) {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, e := s.ensureRoot(in.Parent.SpaceID); e != nil {
		return ports.OriginalMetadata{}, e
	}
	parent, e := s.load(in.Parent.SpaceID, in.Parent.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	if parent.Kind != "directory" {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	if existing, e := s.child(in.Parent.SpaceID, in.Parent.ResourceID, in.Name); e == nil && existing.ID != "" {
		return ports.OriginalMetadata{}, ports.ErrConflict
	} else if e != nil && !errors.Is(e, ports.ErrNotFound) {
		return ports.OriginalMetadata{}, e
	}
	id, e := randomID()
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	r := record{ID: id, SpaceID: in.Parent.SpaceID, ParentID: in.Parent.ResourceID, Name: in.Name, Kind: "directory", ModifiedAt: time.Now().UTC()}
	if e = s.save(r); e != nil {
		return ports.OriginalMetadata{}, e
	}
	return s.metadata(r), nil
}

func (s *Store) Move(_ context.Context, in ports.MoveRequest) (ports.OriginalMetadata, error) {
	if !safeSegment(in.Source.SpaceID) || !safeSegment(in.Source.ResourceID) || !safeSegment(in.DestinationParent.SpaceID) || !safeSegment(in.DestinationParent.ResourceID) || !safeName(in.Name) {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	if in.Source.SpaceID != in.DestinationParent.SpaceID {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.load(in.Source.SpaceID, in.Source.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	if in.ExpectedETag != "" && r.ETag != in.ExpectedETag {
		return ports.OriginalMetadata{}, ports.ErrConflict
	}
	parent, e := s.load(in.DestinationParent.SpaceID, in.DestinationParent.ResourceID)
	if e != nil {
		return ports.OriginalMetadata{}, e
	}
	if parent.Kind != "directory" {
		return ports.OriginalMetadata{}, ports.ErrInvalid
	}
	if existing, e := s.child(in.DestinationParent.SpaceID, in.DestinationParent.ResourceID, in.Name); e == nil && existing.ID != r.ID {
		return ports.OriginalMetadata{}, ports.ErrConflict
	} else if e != nil && !errors.Is(e, ports.ErrNotFound) {
		return ports.OriginalMetadata{}, e
	}
	r.ParentID, r.Name, r.ModifiedAt = in.DestinationParent.ResourceID, in.Name, time.Now().UTC()
	if e = s.save(r); e != nil {
		return ports.OriginalMetadata{}, e
	}
	return s.metadata(r), nil
}
