package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestConcurrentPublishAndReopen(t *testing.T) {
	root := filepath.Join(t.TempDir(), "objects")
	a, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	data := bytes.Repeat([]byte("資料\x00"), 40000)
	key := fmt.Sprintf("%x", sha256.Sum256(data))
	var group sync.WaitGroup
	start := make(chan struct{})
	for i := range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			s := []*Store{a, b}[i%2]
			k, err := s.Put(ctx, data)
			if err != nil || k != key {
				t.Errorf("put: %q %v", k, err)
				return
			}
			got, err := s.Get(ctx, key)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("get: %d bytes, %v", len(got), err)
			}
		}()
	}
	close(start)
	group.Wait()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != key {
		t.Fatalf("unexpected objects %v %v", entries, err)
	}
	reopened, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reopened.Get(ctx, key); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("reopen: %v", err)
	}
}

func TestIntegrityAndValidation(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	key, err := s.Put(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, key); len(got) != 0 || err != nil {
		t.Fatalf("empty: %v", err)
	}
	for _, bad := range []string{"", "../x", strings.ToUpper(key), strings.Repeat("z", 64)} {
		if _, err := s.Get(ctx, bad); !errors.Is(err, ErrInvalidHash) {
			t.Errorf("bad key %q: %v", bad, err)
		}
	}
	if _, err := s.Get(ctx, strings.Repeat("f", 64)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, key), []byte("corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, key); got != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("corrupt read: %v", err)
	}
	if _, err := s.Put(ctx, nil); !errors.Is(err, ErrCorrupt) {
		t.Errorf("corrupt duplicate: %v", err)
	}
}

func TestCancellation(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Put(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, strings.Repeat("0", 64)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("canceled put left %v, %v", entries, err)
	}
}
