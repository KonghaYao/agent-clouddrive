package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core"
)

// A02: an independent Go client calls Core directly, without HTTP.
func TestA02CoreDirectClient(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	if space.Mode != "free" {
		t.Fatalf("mode: %s", space.Mode)
	}

	payload := []byte("# direct client\n中文内容\n")
	first := e.write(t, p, space.ID, "a02-w1", "/direct.md", payload)
	if first.Seq != 1 || first.Hash == "" || first.FileID == "" || first.VersionID == "" {
		t.Fatalf("unexpected write result: %+v", first)
	}

	got := e.read(t, p, space.ID, first.VersionID)
	mustBytes(t, got, payload, "direct read")
	file := e.file(t, p, space.ID, first.FileID)
	if file.Head.ID != first.VersionID || file.Head.Seq != 1 {
		t.Fatalf("head: %+v", file.Head)
	}
	versions := e.versions(t, p, space.ID, first.FileID)
	if len(versions.Versions) != 1 || versions.Versions[0].ID != first.VersionID {
		t.Fatalf("history: %+v", versions)
	}
	t.Logf("A02 core-direct space=%s file=%s version=%s hash=%s", space.ID, first.FileID, first.VersionID, first.Hash)
}

// A03: empty folders, subtree moves, renames, non-empty deletes and cycles.
func TestA03FolderLifecycle(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	ctx := context.Background()

	empty, err := e.store.CreateFolder(ctx, p, space.ID, core.FolderInput{Path: "/empty"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateFolder(ctx, p, space.ID, core.FolderInput{Path: "/docs"}); err != nil {
		t.Fatal(err)
	}
	file := e.write(t, p, space.ID, "a03-w1", "/docs/a.md", []byte("inside"))

	// The empty folder is visible in its parent listing.
	list, err := e.store.ListEntries(ctx, p, space.ID, "", core.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var seenEmpty bool
	for _, entry := range list.Entries {
		if entry.ID == empty.ID && entry.Kind == "folder" {
			seenEmpty = true
		}
	}
	if !seenEmpty {
		t.Fatalf("empty folder is not listed: %+v", list.Entries)
	}

	// Rename a folder; its identity stays stable.
	emptyNow, err := e.store.ResolveEntry(ctx, p, space.ID, "/empty")
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := e.store.MoveFolder(ctx, p, space.ID, emptyNow.ID, core.FolderPatch{Revision: emptyNow.Revision, Path: "/renamed"})
	if err != nil {
		t.Fatal(err)
	}
	if renamed.ID != empty.ID {
		t.Fatalf("folder identity changed: %s -> %s", empty.ID, renamed.ID)
	}

	// Move an entire subtree and keep the file identity and search path.
	docs, err := e.store.ResolveEntry(ctx, p, space.ID, "/docs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.store.MoveFolder(ctx, p, space.ID, docs.ID, core.FolderPatch{Revision: docs.Revision, Path: "/archive"}); err != nil {
		t.Fatal(err)
	}
	moved, err := e.store.ResolveEntry(ctx, p, space.ID, "/archive/a.md")
	if err != nil || moved.ID != file.FileID {
		t.Fatalf("file identity after subtree move: %+v %v", moved, err)
	}

	// Moving a folder into its own subtree is a cycle and must be rejected.
	archive, err := e.store.ResolveEntry(ctx, p, space.ID, "/archive")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.store.MoveFolder(ctx, p, space.ID, archive.ID, core.FolderPatch{Revision: archive.Revision, Path: "/archive/sub"})
	assertCode(t, err, core.ErrPathConflict.Code, "cycle move")

	// A non-empty folder cannot be deleted.
	err = e.store.DeleteFolder(ctx, p, space.ID, archive.ID, archive.Revision)
	assertCode(t, err, core.ErrPathConflict.Code, "non-empty delete")

	// After deleting the file, history and path access are gone; an empty
	// folder remains deletable.
	head := e.file(t, p, space.ID, file.FileID)
	if err := e.store.DeleteFile(ctx, p, space.ID, file.FileID, head.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ResolveEntry(ctx, p, space.ID, "/archive/a.md"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted file resolves: %v", err)
	}
	renamedNow, err := e.store.ResolveEntry(ctx, p, space.ID, "/renamed")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.DeleteFolder(ctx, p, space.ID, renamedNow.ID, renamedNow.Revision); err != nil {
		t.Fatalf("delete empty folder: %v", err)
	}
	if _, err := e.store.ResolveEntry(ctx, p, space.ID, "/renamed"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted folder resolves: %v", err)
	}
	t.Logf("A03 folder=%s moved-file=%s empty-folder=%s", docs.ID, moved.ID, empty.ID)
}

// A04: fixed templates, root/parent/unknown-folder rules, Unicode equivalence.
func TestA04FixedSpaceRules(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	src := e.space(t, p, "free")
	dst := e.space(t, p, "fixed", "/Research", "/Decisions")
	ctx := context.Background()

	// Root and unknown folders are not writable.
	_, err := e.store.Write(ctx, p, dst.ID, core.WriteInput{RequestID: "a04-root", Path: "/root.md", Data: []byte("no"), HasData: true})
	assertCode(t, err, core.ErrForbidden.Code, "fixed root write")
	_, err = e.store.Write(ctx, p, dst.ID, core.WriteInput{RequestID: "a04-outside", Path: "/Other/x.md", Data: []byte("no"), HasData: true})
	assertCode(t, err, core.ErrNotFound.Code, "fixed outside write")
	_, err = e.store.CreateFolder(ctx, p, dst.ID, core.FolderInput{Path: "/Research/sub"})
	assertCode(t, err, core.ErrForbidden.Code, "fixed folder creation")

	// The listed template folder is writable and copyable into.
	ok := e.write(t, p, dst.ID, "a04-ok", "/Research/ok.md", []byte("allowed"))
	if ok.Path != "/Research/ok.md" {
		t.Fatalf("path: %s", ok.Path)
	}
	source := e.write(t, p, src.ID, "a04-src", "/source.md", []byte("copied"))
	copied, err := e.store.Write(ctx, p, dst.ID, core.WriteInput{
		RequestID: "a04-copy", Path: "/Decisions/copied.md",
		Source: &core.SourceVersion{SpaceID: src.ID, VersionID: source.VersionID},
	})
	if err != nil || copied.Hash != source.Hash {
		t.Fatalf("fixed copy: %+v %v", copied, err)
	}

	// Moves are not part of a fixed template.
	folder, err := e.store.ResolveEntry(ctx, p, dst.ID, "/Research")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.store.MoveFolder(ctx, p, dst.ID, folder.ID, core.FolderPatch{Revision: folder.Revision, Path: "/Moved"})
	assertCode(t, err, core.ErrForbidden.Code, "fixed folder move")

	// NFC and NFD spellings of the same name must not create two entries.
	nfc := e.write(t, p, dst.ID, "a04-nfc", "/Research/caf\u00e9.md", []byte("nfc"))
	nfd := "/Research/cafe\u0301.md"
	_, err = e.store.Write(ctx, p, dst.ID, core.WriteInput{RequestID: "a04-nfd", Path: nfd, Data: []byte("nfd"), HasData: true})
	assertCode(t, err, core.ErrPathConflict.Code, "NFD duplicate")
	resolved, err := e.store.ResolveEntry(ctx, p, dst.ID, nfd)
	if err != nil || resolved.ID != nfc.FileID {
		t.Fatalf("NFD resolve did not find the NFC entry: %+v %v", resolved, err)
	}

	// Path variants are rejected consistently by every entry point.
	badPaths := []string{"//Research/x.md", "/Research/./x.md", "/Research/../x.md", "/Research/", "/Research\\x.md", ""}
	for _, bad := range badPaths {
		_, err := e.store.Write(ctx, p, dst.ID, core.WriteInput{RequestID: "a04-bad-" + randHex(t), Path: bad, Data: []byte("x"), HasData: true})
		if err == nil {
			t.Fatalf("path variant %q was accepted", bad)
		}
		if !containsAny(core.Code(err), "invalid_input", "not_found", "path_conflict") {
			t.Fatalf("path variant %q gave %v", bad, err)
		}
		_, err = e.store.CreateFolder(ctx, p, dst.ID, core.FolderInput{Path: bad})
		if err == nil {
			t.Fatalf("folder variant %q was accepted", bad)
		}
		_, err = e.store.ResolveEntry(ctx, p, dst.ID, bad)
		if err == nil {
			t.Fatalf("resolve variant %q was accepted", bad)
		}
	}
	t.Logf("A04 fixed=%s nfc-file=%s copied=%s", dst.ID, nfc.FileID, copied.FileID)
}

// A05: empty, UTF-8 Markdown, binary, same-name-in-different-folders and dedup.
func TestA05ContentFidelityAndDedup(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	ctx := context.Background()
	if _, err := e.store.CreateFolder(ctx, p, space.ID, core.FolderInput{Path: "/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateFolder(ctx, p, space.ID, core.FolderInput{Path: "/b"}); err != nil {
		t.Fatal(err)
	}

	empty := e.write(t, p, space.ID, "a05-empty", "/empty.bin", []byte{})
	mustBytes(t, e.read(t, p, space.ID, empty.VersionID), []byte{}, "empty file")

	markdown := []byte("# 标题\n\n中文 Markdown 内容。\n")
	md := e.write(t, p, space.ID, "a05-md", "/中文 文档.md", markdown)
	mustBytes(t, e.read(t, p, space.ID, md.VersionID), markdown, "Chinese markdown")

	binary := []byte{0x00, 0x01, 0xff, 0xfe, 0x80, 0x00, 'x'}
	bin := e.write(t, p, space.ID, "a05-bin", "/a/blob.bin", binary)
	mustBytes(t, e.read(t, p, space.ID, bin.VersionID), binary, "binary file")

	// Same name, different directories, different bytes.
	left := e.write(t, p, space.ID, "a05-left", "/a/same.bin", []byte("left"))
	right := e.write(t, p, space.ID, "a05-right", "/b/same.bin", []byte("right"))
	if left.FileID == right.FileID {
		t.Fatal("same-name files in different folders share an id")
	}
	mustBytes(t, e.read(t, p, space.ID, left.VersionID), []byte("left"), "left same-name")
	mustBytes(t, e.read(t, p, space.ID, right.VersionID), []byte("right"), "right same-name")

	// Identical content is stored once but remains two logical files.
	dupData := []byte("identical bytes\n")
	dupA := e.write(t, p, space.ID, "a05-dup-a", "/a/dup.md", dupData)
	dupB := e.write(t, p, space.ID, "a05-dup-b", "/b/dup.md", dupData)
	if dupA.FileID == dupB.FileID {
		t.Fatal("deduplicated files share a logical id")
	}
	if dupA.Hash != dupB.Hash {
		t.Fatalf("identical content has different hashes: %s %s", dupA.Hash, dupB.Hash)
	}
	var blobRows int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM acd.blobs WHERE hash=$1`, dupA.Hash).Scan(&blobRows); err != nil {
		t.Fatal(err)
	}
	if blobRows != 1 {
		t.Fatalf("expected one blob row for identical content, got %d", blobRows)
	}
	if _, err := os.Stat(filepath.Join(e.dir, dupA.Hash)); err != nil {
		t.Fatalf("deduplicated blob missing: %v", err)
	}
	t.Logf("A05 hashes empty=%s markdown=%s binary=%s dedup=%s", empty.Hash, md.Hash, bin.Hash, dupA.Hash)
}

// A06: concurrent conflicting updates, first creation and folder creation.
func TestA06ConcurrentConflicts(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	ctx := context.Background()
	base := e.write(t, p, space.ID, "a06-base", "/race.md", []byte("v1"))

	const workers = 16
	results := make([]core.WriteResult, workers)
	errs := make([]error, workers)
	requestIDs := make([]string, workers)
	for i := range requestIDs {
		requestIDs[i] = "a06-update-" + randHex(t)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = e.store.Write(ctx, p, space.ID, core.WriteInput{
				RequestID: requestIDs[i], FileID: base.FileID, BaseVersion: base.VersionID,
				Data: []byte("writer " + strings.Repeat("x", i)), HasData: true,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var success, conflicts int
	var winner core.WriteResult
	for i := 0; i < workers; i++ {
		switch {
		case errs[i] == nil:
			success++
			winner = results[i]
		case core.Code(errs[i]) == core.ErrVersionConflict.Code:
			conflicts++
		default:
			t.Fatalf("worker %d: %v", i, errs[i])
		}
	}
	if success != 1 || conflicts != workers-1 {
		t.Fatalf("same-base race: success=%d conflicts=%d", success, conflicts)
	}
	file := e.file(t, p, space.ID, base.FileID)
	if file.Head.Seq != 2 || file.Head.ID != winner.VersionID {
		t.Fatalf("head after race: %+v winner=%+v", file.Head, winner)
	}
	versions := e.versions(t, p, space.ID, base.FileID)
	if len(versions.Versions) != 2 || versions.Versions[0].Seq != 2 {
		t.Fatalf("history after race: %+v", versions.Versions)
	}

	// Concurrent first creation of one path has exactly one winner.
	createErr := make([]error, workers)
	createOut := make([]core.WriteResult, workers)
	createIDs := make([]string, workers)
	for i := range createIDs {
		createIDs[i] = "a06-create-" + randHex(t)
	}
	start = make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			createOut[i], createErr[i] = e.store.Write(ctx, p, space.ID, core.WriteInput{
				RequestID: createIDs[i], Path: "/first.md",
				Data: []byte("first " + strings.Repeat("y", i)), HasData: true,
			})
		}(i)
	}
	close(start)
	wg.Wait()
	success = 0
	for i := 0; i < workers; i++ {
		switch {
		case createErr[i] == nil:
			success++
		case core.Code(createErr[i]) == core.ErrPathConflict.Code:
		default:
			t.Fatalf("create worker %d: %v", i, createErr[i])
		}
	}
	if success != 1 {
		t.Fatalf("first-create race: %d successes", success)
	}

	// Concurrent creation of the same folder has exactly one winner.
	folderErr := make([]error, workers)
	start = make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, folderErr[i] = e.store.CreateFolder(ctx, p, space.ID, core.FolderInput{Path: "/folder-race"})
		}(i)
	}
	close(start)
	wg.Wait()
	success = 0
	for i := 0; i < workers; i++ {
		switch {
		case folderErr[i] == nil:
			success++
		case core.Code(folderErr[i]) == core.ErrPathConflict.Code:
		default:
			t.Fatalf("folder worker %d: %v", i, folderErr[i])
		}
	}
	if success != 1 {
		t.Fatalf("folder race: %d successes", success)
	}
	t.Logf("A06 winner=%s seq=%d conflicts=%d workers=%d", winner.VersionID, winner.Seq, conflicts, workers)
}

// A07: identical concurrent requests, replay after a lost response, and key reuse.
func TestA07Idempotency(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	ctx := context.Background()
	const workers = 16
	body := []byte("exactly once\n")
	outs := make([]core.WriteResult, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			outs[i], errs[i] = e.store.Write(ctx, p, space.ID, core.WriteInput{
				RequestID: "a07-once", Path: "/once.md", Data: body, HasData: true,
			})
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if outs[i] != outs[0] {
			t.Fatalf("worker %d returned %+v, want %+v", i, outs[i], outs[0])
		}
	}
	versions := e.versions(t, p, space.ID, outs[0].FileID)
	if len(versions.Versions) != 1 {
		t.Fatalf("identical requests produced %d versions", len(versions.Versions))
	}

	// The response may have been lost; replaying the exact request is safe.
	replay, err := e.store.Write(ctx, p, space.ID, core.WriteInput{
		RequestID: "a07-once", Path: "/once.md", Data: body, HasData: true,
	})
	if err != nil || replay != outs[0] {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	// Same key with different input is a conflict, not a new version.
	_, err = e.store.Write(ctx, p, space.ID, core.WriteInput{
		RequestID: "a07-once", Path: "/once.md", Data: []byte("different"), HasData: true,
	})
	assertCode(t, err, core.ErrRequestConflict.Code, "same key different data")

	// Space creation is idempotent in the same way.
	first, err := e.store.CreateSpace(ctx, p, core.SpaceInput{RequestID: "a07-space", Name: "idem", Mode: "free"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.store.CreateSpace(ctx, p, core.SpaceInput{RequestID: "a07-space", Name: "idem", Mode: "free"})
	if err != nil || second.ID != first.ID {
		t.Fatalf("space replay: %+v %v", second, err)
	}
	_, err = e.store.CreateSpace(ctx, p, core.SpaceInput{RequestID: "a07-space", Name: "other", Mode: "free"})
	assertCode(t, err, core.ErrRequestConflict.Code, "space key reuse")
	t.Logf("A07 file=%s version=%s workers=%d", outs[0].FileID, outs[0].VersionID, workers)
}

// A08: three versions, rename, restore v1 as v4, read every pinned version.
func TestA08RestoreAndHistory(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	ctx := context.Background()

	v1data := []byte("version one\n")
	v2data := []byte("version two\n")
	v3data := []byte("version three\n")
	v1 := e.write(t, p, space.ID, "a08-v1", "/history.md", v1data)
	v2 := e.update(t, p, space.ID, "a08-v2", v1.FileID, v1.VersionID, v2data)
	v3 := e.update(t, p, space.ID, "a08-v3", v1.FileID, v2.VersionID, v3data)

	// Rename the file; the file identity must not change.
	file := e.file(t, p, space.ID, v1.FileID)
	newPath := "/renamed.md"
	if _, err := e.store.PatchFile(ctx, p, space.ID, v1.FileID, core.FilePatch{Revision: file.Revision, Path: &newPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ResolveEntry(ctx, p, space.ID, "/history.md"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("old path still resolves: %v", err)
	}
	resolved, err := e.store.ResolveEntry(ctx, p, space.ID, newPath)
	if err != nil || resolved.ID != v1.FileID {
		t.Fatalf("renamed resolve: %+v %v", resolved, err)
	}

	// Restore v1 by copying it onto the current head; this creates v4.
	file = e.file(t, p, space.ID, v1.FileID)
	restored, err := e.store.Write(ctx, p, space.ID, core.WriteInput{
		RequestID: "a08-restore", FileID: v1.FileID, BaseVersion: file.Head.ID,
		Source: &core.SourceVersion{SpaceID: space.ID, VersionID: v1.VersionID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if restored.Seq != 4 || restored.Hash != v1.Hash {
		t.Fatalf("restore: %+v v1=%+v", restored, v1)
	}
	mustBytes(t, e.read(t, p, space.ID, restored.VersionID), v1data, "restored bytes")

	// Every historical version keeps its id and bytes in stable order.
	want := map[string][]byte{v1.VersionID: v1data, v2.VersionID: v2data, v3.VersionID: v3data, restored.VersionID: v1data}
	versions := e.versions(t, p, space.ID, v1.FileID)
	if len(versions.Versions) != 4 {
		t.Fatalf("history length: %d", len(versions.Versions))
	}
	for i, version := range versions.Versions {
		if version.Seq != int64(4-i) {
			t.Fatalf("version order at %d: seq %d", i, version.Seq)
		}
		mustBytes(t, e.read(t, p, space.ID, version.ID), want[version.ID], "pinned version "+version.ID)
	}
	t.Logf("A08 file=%s v1=%s v2=%s v3=%s v4=%s", v1.FileID, v1.VersionID, v2.VersionID, v3.VersionID, restored.VersionID)
}

// A16: size boundaries, invalid input, missing preconditions and zero bytes.
func TestA16LimitsAndInvalidInput(t *testing.T) {
	e := newEnv(t)
	p := e.actor(t)
	space := e.space(t, p, "free")
	ctx := context.Background()

	// One byte below, exactly at, and one byte above the limit.
	below := make([]byte, core.MaxBytes-1)
	at := make([]byte, core.MaxBytes)
	above := make([]byte, core.MaxBytes+1)
	for i := range above {
		above[i] = byte(i)
	}
	if out := e.write(t, p, space.ID, "a16-below", "/below.bin", below); out.Size != int64(len(below)) {
		t.Fatalf("below size: %d", out.Size)
	}
	if out := e.write(t, p, space.ID, "a16-at", "/at.bin", at); out.Size != int64(len(at)) {
		t.Fatalf("at size: %d", out.Size)
	}
	filesBefore, err := e.store.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.store.Write(ctx, p, space.ID, core.WriteInput{
		RequestID: "a16-above", Path: "/above.bin", Data: above, HasData: true,
	})
	assertCode(t, err, core.ErrTooLarge.Code, "one byte over")
	filesAfter, err := e.store.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if filesAfter.Versions != filesBefore.Versions {
		t.Fatalf("oversized write left a version: before=%d after=%d", filesBefore.Versions, filesAfter.Versions)
	}
	sum := sha256.Sum256(above)
	var blobRows int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM acd.blobs WHERE hash=$1`,
		hex.EncodeToString(sum[:])).Scan(&blobRows); err != nil {
		t.Fatal(err)
	}
	if blobRows != 0 {
		t.Fatalf("oversized content left a blob row")
	}

	// Zero bytes are valid.
	zero := e.write(t, p, space.ID, "a16-zero", "/zero.bin", []byte{})
	mustBytes(t, e.read(t, p, space.ID, zero.VersionID), []byte{}, "zero-byte read")

	base := e.write(t, p, space.ID, "a16-base", "/valid.md", []byte("valid"))
	cases := []struct {
		name string
		in   core.WriteInput
	}{
		{"missing request id", core.WriteInput{Path: "/x.md", Data: []byte("x"), HasData: true}},
		{"neither path nor file", core.WriteInput{RequestID: "a16-1", Data: []byte("x"), HasData: true}},
		{"both path and file", core.WriteInput{RequestID: "a16-2", Path: "/x.md", FileID: base.FileID, Data: []byte("x"), HasData: true}},
		{"neither data nor source", core.WriteInput{RequestID: "a16-3", Path: "/x.md"}},
		{"both data and source", core.WriteInput{RequestID: "a16-4", Path: "/x.md", Data: []byte("x"), HasData: true,
			Source: &core.SourceVersion{SpaceID: space.ID, VersionID: base.VersionID}}},
		{"update without base", core.WriteInput{RequestID: "a16-5", FileID: base.FileID, Data: []byte("x"), HasData: true}},
		{"ttl and expires both", func() core.WriteInput {
			ttl := int64(60)
			future := time.Now().Add(time.Hour)
			return core.WriteInput{RequestID: "a16-6", Path: "/x.md", Data: []byte("x"), HasData: true, TTLSeconds: &ttl, ExpiresAt: &future}
		}()},
		{"zero ttl", func() core.WriteInput {
			ttl := int64(0)
			return core.WriteInput{RequestID: "a16-7", Path: "/x.md", Data: []byte("x"), HasData: true, TTLSeconds: &ttl}
		}()},
		{"past expiry", func() core.WriteInput {
			past := time.Now().Add(-time.Hour)
			return core.WriteInput{RequestID: "a16-8", Path: "/x.md", Data: []byte("x"), HasData: true, ExpiresAt: &past}
		}()},
		{"invalid metadata", core.WriteInput{RequestID: "a16-9", Path: "/x.md", Data: []byte("x"), HasData: true,
			Metadata: map[string]any{"big": strings.Repeat("m", core.MaxMetadataBytes+1)}}},
	}
	secrets := []string{testDSN(t), e.dir, "pgx", "SQLSTATE"}
	for _, tc := range cases {
		_, err := e.store.Write(ctx, p, space.ID, tc.in)
		assertCode(t, err, core.ErrInvalid.Code, tc.name)
		// Errors must not leak the database DSN or the blob directory.
		for _, secret := range secrets {
			if strings.Contains(core.Message(err), secret) {
				t.Fatalf("%s: error message leaks %q: %s", tc.name, secret, core.Message(err))
			}
		}
	}
	t.Logf("A16 max_bytes=%d below=%d at=%d versions=%d", core.MaxBytes, len(below), len(at), filesAfter.Versions)
}
