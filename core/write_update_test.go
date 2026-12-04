package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWriteUpdateMetadataAndExpiry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p, space := owner(t, s, "update-"+newID())

	first, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "upd-create", Path: "/doc.md", Data: []byte("version one"), HasData: true,
		Metadata: map[string]any{"team": "alpha"},
	})
	if err != nil {
		t.Fatal(err)
	}

	ttl := int64(3600)
	update := WriteInput{
		RequestID: "upd-meta-ttl", FileID: first.FileID, BaseVersion: first.VersionID,
		Data: []byte("version two"), HasData: true,
		Metadata:   map[string]any{"team": "beta", "priority": 2},
		TTLSeconds: &ttl,
	}
	updated, err := s.Write(ctx, p, space.ID, update)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Seq != 2 {
		t.Fatalf("seq = %d, want 2", updated.Seq)
	}
	// Replaying the same request returns the original result and appends no
	// version.
	replayed, err := s.Write(ctx, p, space.ID, update)
	if err != nil || replayed != updated {
		t.Fatalf("replay: %+v %v", replayed, err)
	}

	file, err := s.GetFile(ctx, p, space.ID, first.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if file.Revision != 2 || file.Head.ID != updated.VersionID {
		t.Fatalf("updated file: %+v", file)
	}
	if file.Metadata["team"] != "beta" || file.Metadata["priority"] != float64(2) {
		t.Fatalf("metadata was not replaced: %+v", file.Metadata)
	}
	if _, ok := file.Metadata["team"]; !ok || len(file.Metadata) != 2 {
		t.Fatalf("metadata replacement left stale keys: %+v", file.Metadata)
	}
	if file.ExpiresAt == nil || !file.ExpiresAt.After(time.Now().Add(55*time.Minute)) {
		t.Fatalf("ttl_seconds did not set expires_at: %v", file.ExpiresAt)
	}

	// The derived search index carries the new metadata.
	hits, err := s.Search(ctx, p, space.ID, SearchInput{Metadata: map[string]any{"team": "beta"}})
	if err != nil || len(hits.Hits) != 1 || hits.Hits[0].FileID != first.FileID {
		t.Fatalf("search by new metadata: %+v %v", hits, err)
	}
	old, err := s.Search(ctx, p, space.ID, SearchInput{Metadata: map[string]any{"team": "alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(old.Hits) != 0 {
		t.Fatalf("search still matches replaced metadata: %+v", old.Hits)
	}

	// An absolute expiry updates files.expires_at without touching metadata.
	expiry := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	absolute, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "upd-expires", FileID: first.FileID, BaseVersion: updated.VersionID,
		Data: []byte("version three"), HasData: true, ExpiresAt: &expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err = s.GetFile(ctx, p, space.ID, first.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if file.ExpiresAt == nil || !file.ExpiresAt.Equal(expiry) {
		t.Fatalf("expires_at = %v, want %v", file.ExpiresAt, expiry)
	}
	if file.Metadata["team"] != "beta" {
		t.Fatalf("metadata changed when omitted: %+v", file.Metadata)
	}

	// An explicit empty object clears all metadata.
	if _, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "upd-clear-meta", FileID: first.FileID, BaseVersion: absolute.VersionID,
		Data: []byte("version four"), HasData: true, Metadata: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	file, err = s.GetFile(ctx, p, space.ID, first.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Metadata) != 0 {
		t.Fatalf("empty metadata object did not clear metadata: %+v", file.Metadata)
	}

	// ttl_seconds and expires_at remain mutually exclusive on update.
	if _, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "upd-both", FileID: first.FileID, BaseVersion: file.Head.ID,
		Data: []byte("version five"), HasData: true, TTLSeconds: &ttl, ExpiresAt: &expiry,
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ttl_seconds + expires_at = %v, want invalid_input", err)
	}
}
