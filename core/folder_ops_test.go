package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

func mustFolder(t *testing.T, s *Store, p Principal, spaceID, path string) Entry {
	t.Helper()
	entry, err := s.CreateFolder(context.Background(), p, spaceID, FolderInput{Path: path})
	if err != nil {
		t.Fatalf("create folder %s: %v", path, err)
	}
	return entry
}

func mustWrite(t *testing.T, s *Store, p Principal, spaceID, requestID, path, body string) WriteResult {
	t.Helper()
	out, err := s.Write(context.Background(), p, spaceID, WriteInput{
		RequestID: requestID, Path: path, Data: []byte(body), HasData: true,
	})
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return out
}

func TestMoveFileUpdatesParentID(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p, space := owner(t, s, "move-file-"+newID())

	src := mustFolder(t, s, p, space.ID, "/src")
	dst := mustFolder(t, s, p, space.ID, "/dst")
	created := mustWrite(t, s, p, space.ID, "move-file-w1", "/src/a.md", "payload")

	file, err := s.GetFile(ctx, p, space.ID, created.FileID)
	if err != nil {
		t.Fatal(err)
	}
	newPath := "/dst/a.md"
	moved, err := s.PatchFile(ctx, p, space.ID, created.FileID, FilePatch{Revision: file.Revision, Path: &newPath})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Path != newPath || moved.ParentID != dst.ID {
		t.Fatalf("moved file response: %+v (want parent %s)", moved, dst.ID)
	}
	var dbParent string
	if err := s.db.QueryRow(ctx, `SELECT parent_id FROM acd.entries WHERE space_id=$1 AND id=$2`,
		space.ID, created.FileID).Scan(&dbParent); err != nil {
		t.Fatal(err)
	}
	if dbParent != dst.ID {
		t.Fatalf("database parent_id = %s, want %s", dbParent, dst.ID)
	}

	srcPage, err := s.ListEntries(ctx, p, space.ID, src.ID, ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(srcPage.Entries) != 0 {
		t.Fatalf("source listing still contains the moved file: %+v", srcPage.Entries)
	}
	dstPage, err := s.ListEntries(ctx, p, space.ID, dst.ID, ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(dstPage.Entries) != 1 || dstPage.Entries[0].ID != created.FileID || dstPage.Entries[0].ParentID != dst.ID {
		t.Fatalf("target listing: %+v", dstPage.Entries)
	}

	if _, err := s.ResolveEntry(ctx, p, space.ID, "/src/a.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old path still resolves: %v", err)
	}
	resolved, err := s.ResolveEntry(ctx, p, space.ID, newPath)
	if err != nil || resolved.ID != created.FileID || resolved.ParentID != dst.ID {
		t.Fatalf("target resolve: %+v %v", resolved, err)
	}

	// The source folder is now empty and can be removed.
	srcNow, err := s.ResolveEntry(ctx, p, space.ID, "/src")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFolder(ctx, p, space.ID, srcNow.ID, srcNow.Revision); err != nil {
		t.Fatalf("delete source folder: %v", err)
	}
	if _, err := s.ResolveEntry(ctx, p, space.ID, "/src"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted source folder resolves: %v", err)
	}
}

func TestMoveFolderUpdatesParentID(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p, space := owner(t, s, "move-folder-"+newID())

	src := mustFolder(t, s, p, space.ID, "/fsrc")
	dst := mustFolder(t, s, p, space.ID, "/fdst")
	sub := mustFolder(t, s, p, space.ID, "/fsrc/sub")
	leaf := mustFolder(t, s, p, space.ID, "/fsrc/sub/leaf")

	moved, err := s.MoveFolder(ctx, p, space.ID, sub.ID, FolderPatch{Revision: sub.Revision, Path: "/fdst/sub"})
	if err != nil {
		t.Fatal(err)
	}
	if moved.Path != "/fdst/sub" || moved.ParentID != dst.ID {
		t.Fatalf("moved folder response: %+v (want parent %s)", moved, dst.ID)
	}
	var dbParent string
	if err := s.db.QueryRow(ctx, `SELECT parent_id FROM acd.entries WHERE space_id=$1 AND id=$2`,
		space.ID, sub.ID).Scan(&dbParent); err != nil {
		t.Fatal(err)
	}
	if dbParent != dst.ID {
		t.Fatalf("database parent_id = %s, want %s", dbParent, dst.ID)
	}

	// Moving a folder must not reparent its descendants: the leaf still points
	// at the moved folder id.
	var leafParent string
	if err := s.db.QueryRow(ctx, `SELECT parent_id FROM acd.entries WHERE space_id=$1 AND id=$2`,
		space.ID, leaf.ID).Scan(&leafParent); err != nil {
		t.Fatal(err)
	}
	if leafParent != sub.ID {
		t.Fatalf("descendant parent_id = %s, want %s", leafParent, sub.ID)
	}

	srcPage, err := s.ListEntries(ctx, p, space.ID, src.ID, ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(srcPage.Entries) != 0 {
		t.Fatalf("source listing still contains the moved folder: %+v", srcPage.Entries)
	}
	dstPage, err := s.ListEntries(ctx, p, space.ID, dst.ID, ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(dstPage.Entries) != 1 || dstPage.Entries[0].ID != sub.ID || dstPage.Entries[0].ParentID != dst.ID {
		t.Fatalf("target listing: %+v", dstPage.Entries)
	}

	resolved, err := s.ResolveEntry(ctx, p, space.ID, "/fdst/sub/leaf")
	if err != nil || resolved.ID != leaf.ID || resolved.ParentID != sub.ID {
		t.Fatalf("target leaf resolve: %+v %v", resolved, err)
	}

	srcNow, err := s.ResolveEntry(ctx, p, space.ID, "/fsrc")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFolder(ctx, p, space.ID, srcNow.ID, srcNow.Revision); err != nil {
		t.Fatalf("delete source folder: %v", err)
	}
	if _, err := s.ResolveEntry(ctx, p, space.ID, "/fsrc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted source folder resolves: %v", err)
	}
}

func TestDeleteFolderPurgesInvisibleFiles(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p, space := owner(t, s, "purge-"+newID())

	countRows := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A soft-deleted file no longer blocks folder deletion.
	softFolder := mustFolder(t, s, p, space.ID, "/soft")
	softFile := mustWrite(t, s, p, space.ID, "purge-soft-w1", "/soft/a.md", "soft")
	softHead, err := s.GetFile(ctx, p, space.ID, softFile.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFile(ctx, p, space.ID, softFile.FileID, softHead.Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFolder(ctx, p, space.ID, softFolder.ID, softFolder.Revision); err != nil {
		t.Fatalf("delete folder with soft-deleted file: %v", err)
	}
	if _, err := s.ResolveEntry(ctx, p, space.ID, "/soft"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted folder resolves: %v", err)
	}
	for _, table := range []string{"acd.entries", "acd.files", "acd.versions", "acd.search_docs"} {
		column := "id"
		if table == "acd.files" {
			column = "entry_id"
		}
		if table == "acd.versions" {
			column = "file_id"
		}
		if table == "acd.search_docs" {
			column = "file_id"
		}
		if n := countRows(`SELECT count(*) FROM `+table+` WHERE space_id=$1 AND `+column+`=$2`,
			space.ID, softFile.FileID); n != 0 {
			t.Fatalf("%s still has %d rows for the purged file", table, n)
		}
	}

	// The same path can be recreated and reused.
	mustFolder(t, s, p, space.ID, "/soft")
	recreated := mustWrite(t, s, p, space.ID, "purge-soft-w2", "/soft/a.md", "recreated")
	if _, err := s.GetFile(ctx, p, space.ID, recreated.FileID); err != nil {
		t.Fatalf("recreated file: %v", err)
	}

	// A live file still blocks deletion.
	liveFolder := mustFolder(t, s, p, space.ID, "/live")
	mustWrite(t, s, p, space.ID, "purge-live-w1", "/live/a.md", "live")
	if err := s.DeleteFolder(ctx, p, space.ID, liveFolder.ID, liveFolder.Revision); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("live file folder delete = %v, want path_conflict", err)
	}

	// Any child folder blocks deletion, even an empty one.
	parent := mustFolder(t, s, p, space.ID, "/parent")
	mustFolder(t, s, p, space.ID, "/parent/sub")
	if err := s.DeleteFolder(ctx, p, space.ID, parent.ID, parent.Revision); !errors.Is(err, ErrPathConflict) {
		t.Fatalf("child folder delete = %v, want path_conflict", err)
	}

	// An expired file with a share is purged, the share stops resolving and the
	// path becomes reusable.
	expiredFolder := mustFolder(t, s, p, space.ID, "/expired")
	ttl := int64(1)
	expired, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "purge-expired-w1", Path: "/expired/a.md", Data: []byte("expiring"), HasData: true,
		TTLSeconds: &ttl,
	})
	if err != nil {
		t.Fatal(err)
	}
	share, err := s.CreateShare(ctx, p, space.ID, ShareInput{
		FileID: expired.FileID, VersionID: expired.VersionID, TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := s.GetFile(ctx, p, space.ID, expired.FileID)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatalf("waiting for expiry: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("file did not expire within 5s")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := s.DeleteFolder(ctx, p, space.ID, expiredFolder.ID, expiredFolder.Revision); err != nil {
		t.Fatalf("delete folder with expired file: %v", err)
	}
	if _, err := s.ReadShared(ctx, share.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("share still resolves after folder purge: %v", err)
	}
	if n := countRows(`SELECT count(*) FROM acd.shares WHERE space_id=$1 AND file_id=$2`,
		space.ID, expired.FileID); n != 0 {
		t.Fatalf("shares still has %d rows for the purged file", n)
	}
	if n := countRows(`SELECT count(*) FROM acd.versions WHERE space_id=$1 AND file_id=$2`,
		space.ID, expired.FileID); n != 0 {
		t.Fatalf("versions still has %d rows for the purged file", n)
	}
	mustFolder(t, s, p, space.ID, "/expired")
	mustWrite(t, s, p, space.ID, "purge-expired-w2", "/expired/a.md", "recreated")
}
