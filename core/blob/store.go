// Package blob stores immutable content on a local filesystem. A successful
// Put makes the complete object visible under its lowercase SHA-256 digest.
// The directory must be private to the service and support hard links and
// directory sync. Callers enforce upload limits and authorize reads.
package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	ErrInvalidHash = errors.New("invalid blob digest")
	ErrCorrupt     = errors.New("blob integrity check failed")
)

// Store can be shared by concurrent readers and writers.
type Store struct {
	root string
}

func New(root string) (*Store, error) {
	if root == "" {
		return nil, errors.New("missing blob directory")
	}
	path, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	return &Store{root: path}, nil
}

// Put stages and syncs the complete object before linking it into place.
// A retry after an ambiguous failure is safe. Existing objects are verified,
// never overwritten, even when multiple writers race to publish one digest.
func (s *Store) Put(ctx context.Context, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(s.root, ".pending-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	digest, err := copyHashed(ctx, f, bytes.NewReader(data))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	published := false
	for attempt := 0; attempt < 8; attempt++ {
		err := os.Link(f.Name(), filepath.Join(s.root, digest))
		if err == nil {
			published = true
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		if err := s.read(ctx, digest, io.Discard); err == nil {
			published = true
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		// A concurrent collector removed the object between link and read;
		// retry so the caller never observes a successful Put with no blob.
	}
	if !published {
		return "", fmt.Errorf("blob %s could not be published after concurrent reclamation", digest)
	}
	// A concurrent writer may have linked the object without syncing yet.
	dir, err := os.Open(s.root)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return "", err
	}
	return digest, nil
}

// Get returns verified bytes. A missing object matches fs.ErrNotExist.
func (s *Store) Get(ctx context.Context, hash string) ([]byte, error) {
	var b bytes.Buffer
	if err := s.read(ctx, hash, &b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Exists reports whether a complete object is present. It does not hash the
// contents; callers that need integrity use Get.
func (s *Store) Exists(ctx context.Context, hash string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := checkKey(hash); err != nil {
		return false, err
	}
	info, err := os.Lstat(filepath.Join(s.root, hash))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

// Info describes one immutable object found by List.
type Info struct {
	Hash     string
	Size     int64
	Modified time.Time
}

// List returns the complete objects currently present in the store. Temporary
// files, symlinks and names that are not SHA-256 digests are ignored. The
// result is sorted by hash so callers can reconcile deterministically.
func (s *Store) List(ctx context.Context) ([]Info, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		if err := checkKey(name); err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		out = append(out, Info{Hash: name, Size: info.Size(), Modified: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out, nil
}

// Delete removes an object and syncs the directory. Missing objects are not an
// error, which makes crash recovery and GC retries idempotent.
func (s *Store) Delete(ctx context.Context, hash string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkKey(hash); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(s.root, hash))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir, err := os.Open(s.root)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil && !errors.Is(err, fs.ErrInvalid) {
		return err
	}
	return nil
}

// Healthy verifies the directory is writable and syncable.
func (s *Store) Healthy(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.root, ".health-")
	if err != nil {
		return err
	}
	name := f.Name()
	if _, err := f.Write([]byte("ok")); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

func checkKey(key string) error {
	if len(key) != sha256.Size*2 {
		return ErrInvalidHash
	}
	raw, err := hex.DecodeString(key)
	if err != nil || hex.EncodeToString(raw) != key {
		return ErrInvalidHash
	}
	return nil
}

func (s *Store) read(ctx context.Context, key string, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkKey(key); err != nil {
		return err
	}
	path := filepath.Join(s.root, key)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: non-regular object %s", ErrCorrupt, key)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	digest, err := copyHashed(ctx, w, f)
	if err != nil {
		return err
	}
	if digest != key {
		return fmt.Errorf("%w: %s", ErrCorrupt, key)
	}
	return nil
}

// Check cancellation between bounded chunks, including when a Reader has
// an optimized WriteTo implementation that would otherwise bypass checks.
func copyHashed(ctx context.Context, dst io.Writer, src io.Reader) (string, error) {
	h := sha256.New()
	w := io.MultiWriter(dst, h)
	buf := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := src.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return "", writeErr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CleanTemp removes abandoned staging and health files older than the cutoff.
// Complete content-addressed objects are never touched.
func (s *Store) CleanTemp(ctx context.Context, olderThan time.Time) (int, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, ".pending-") && !strings.HasPrefix(name, ".health-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return removed, err
		}
		if info.ModTime().After(olderThan) {
			continue
		}
		if err := os.Remove(filepath.Join(s.root, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
		removed++
	}
	if removed > 0 {
		dir, err := os.Open(s.root)
		if err != nil {
			return removed, err
		}
		defer dir.Close()
		if err := dir.Sync(); err != nil && !errors.Is(err, fs.ErrInvalid) {
			return removed, err
		}
	}
	return removed, nil
}
