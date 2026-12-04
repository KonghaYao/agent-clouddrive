package core

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ACD_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	store, err := blob.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(pool, store)
}

func owner(t *testing.T, s *Store, name string) (Principal, Space) {
	t.Helper()
	p := Principal{ID: name, CreateSpace: true}
	space, err := s.CreateSpace(context.Background(), p, SpaceInput{
		RequestID: "space-" + name + "-" + newID(),
		Name:      "test space",
		Mode:      "free",
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, space
}

func TestWriteReadHistorySearchAndShare(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p, space := owner(t, s, "alice-"+newID())
	if _, err := s.CreateFolder(ctx, p, space.ID, FolderInput{Path: "/notes"}); err != nil {
		t.Fatal(err)
	}

	first, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "w1", Path: "/notes/a.md", HasData: true, Data: []byte("# 中文标题\nhello"),
		Metadata: map[string]any{"topic": "test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Seq != 1 || first.Path != "/notes/a.md" {
		t.Fatalf("unexpected write: %+v", first)
	}
	// Replay returns the original commit.
	replayed, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "w1", Path: "/notes/a.md", HasData: true, Data: []byte("# 中文标题\nhello"),
		Metadata: map[string]any{"topic": "test"},
	})
	if err != nil || replayed != first {
		t.Fatalf("replay: %+v %v", replayed, err)
	}

	file, err := s.GetFile(ctx, p, space.ID, first.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if file.Head.Seq != 1 || file.Metadata["topic"] != "test" {
		t.Fatalf("file: %+v", file)
	}
	version, data, err := s.ReadVersion(ctx, p, space.ID, first.VersionID)
	if err != nil || string(data) != "# 中文标题\nhello" || version.Seq != 1 {
		t.Fatalf("read version: %+v %q %v", version, data, err)
	}

	second, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "w2", FileID: first.FileID, BaseVersion: first.VersionID,
		HasData: true, Data: []byte("# 中文标题\nversion two"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Seq != 2 {
		t.Fatalf("seq: %+v", second)
	}
	_, err = s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "w3", FileID: first.FileID, BaseVersion: first.VersionID,
		HasData: true, Data: []byte("stale"),
	})
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale write: %v", err)
	}

	versions, err := s.ListVersions(ctx, p, space.ID, first.FileID, ListOptions{})
	if err != nil || len(versions.Versions) != 2 || versions.Versions[0].Seq != 2 {
		t.Fatalf("versions: %+v %v", versions, err)
	}

	hits, err := s.Search(ctx, p, space.ID, SearchInput{Query: "中文"})
	if err != nil || len(hits.Hits) != 1 || hits.Hits[0].VersionID != second.VersionID {
		t.Fatalf("search: %+v %v", hits, err)
	}
	if hits, err = s.Search(ctx, p, space.ID, SearchInput{Metadata: map[string]any{"topic": "test"}}); err != nil || len(hits.Hits) != 1 {
		t.Fatalf("metadata search: %+v %v", hits, err)
	}

	share, err := s.CreateShare(ctx, p, space.ID, ShareInput{FileID: first.FileID, VersionID: first.VersionID, TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	download, err := s.ReadShared(ctx, share.Token)
	if err != nil || string(download.Data) != "# 中文标题\nhello" {
		t.Fatalf("share: %q %v", download.Data, err)
	}
	if err = s.RevokeShare(ctx, p, space.ID, share.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadShared(ctx, share.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked share: %v", err)
	}

	folder, err := s.ResolveEntry(ctx, p, space.ID, "/notes")
	if err != nil {
		t.Fatal(err)
	}
	moved, err := s.MoveFolder(ctx, p, space.ID, folder.ID, FolderPatch{Revision: folder.Revision, Path: "/archive"})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Path != "/archive" {
		t.Fatalf("moved: %+v", moved)
	}
	entry, err := s.ResolveEntry(ctx, p, space.ID, "/archive/a.md")
	if err != nil || entry.ID != first.FileID {
		t.Fatalf("resolve after move: %+v %v", entry, err)
	}
	hits, err = s.Search(ctx, p, space.ID, SearchInput{Query: "version two"})
	if err != nil || len(hits.Hits) != 1 || hits.Hits[0].Path != "/archive/a.md" {
		t.Fatalf("search after move: %+v %v", hits, err)
	}
	folderNow, err := s.ResolveEntry(ctx, p, space.ID, "/archive")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteFolder(ctx, p, space.ID, folderNow.ID, folderNow.Revision); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("non-empty delete: %v", err)
	}
	if err = s.DeleteFile(ctx, p, space.ID, first.FileID, 2); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	current, _ := s.GetFile(ctx, p, space.ID, first.FileID)
	if err = s.DeleteFile(ctx, p, space.ID, first.FileID, current.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = s.GetFile(ctx, p, space.ID, first.FileID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted get: %v", err)
	}
	if _, err = s.Search(ctx, p, space.ID, SearchInput{Query: "version two"}); err != nil {
		t.Fatal(err)
	}
}

func TestFixedTemplateAndCrossSpaceCopy(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p := Principal{ID: "bob-" + newID(), CreateSpace: true}
	src, err := s.CreateSpace(ctx, p, SpaceInput{RequestID: "s1", Name: "source", Mode: "free"})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := s.CreateSpace(ctx, p, SpaceInput{RequestID: "s2", Name: "destination", Mode: "fixed", Folders: []string{"/Research"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Write(ctx, p, dst.ID, WriteInput{RequestID: "root", Path: "/root.md", HasData: true, Data: []byte("no")}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("fixed root write: %v", err)
	}
	if _, err = s.Write(ctx, p, dst.ID, WriteInput{RequestID: "outside", Path: "/other/root.md", HasData: true, Data: []byte("no")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outside folder write: %v", err)
	}
	first, err := s.Write(ctx, p, src.ID, WriteInput{RequestID: "src1", Path: "/shared.md", HasData: true, Data: []byte("fixed content")})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := s.Write(ctx, p, dst.ID, WriteInput{
		RequestID: "copy1", Path: "/Research/copied.md",
		Source: &SourceVersion{SpaceID: src.ID, VersionID: first.VersionID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if copied.Hash != first.Hash {
		t.Fatalf("copy hash: %+v %+v", copied, first)
	}
	versions, err := s.ListVersions(ctx, p, dst.ID, copied.FileID, ListOptions{})
	if err != nil || len(versions.Versions) != 1 {
		t.Fatalf("copy versions: %+v %v", versions, err)
	}
}
