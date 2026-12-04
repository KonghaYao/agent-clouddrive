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
	if err := os.Link(f.Name(), filepath.Join(s.root, digest)); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		if err := s.read(ctx, digest, io.Discard); err != nil {
			return "", err
		}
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

func (s *Store) read(ctx context.Context, key string, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(key) != sha256.Size*2 {
		return ErrInvalidHash
	}
	raw, err := hex.DecodeString(key)
	if err != nil || hex.EncodeToString(raw) != key {
		return ErrInvalidHash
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
