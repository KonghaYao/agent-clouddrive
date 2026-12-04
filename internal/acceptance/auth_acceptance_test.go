package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5/pgxpool"
)

func newStoreAt(t *testing.T, dir string) *core.Store {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := core.Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	bs, err := blob.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return core.New(pool, bs)
}

// A09: owner, writer, reader and outsider; forged identity, metadata and ids.
func TestA09RolesAndForgery(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.actor(t)
	writer := e.actor(t)
	reader := e.actor(t)
	outsider := e.actor(t)
	space := e.space(t, owner, "free")
	e.grant(t, space.ID, writer.ID, core.RoleWriter)
	e.grant(t, space.ID, reader.ID, core.RoleReader)

	if _, err := e.store.CreateFolder(ctx, writer, space.ID, core.FolderInput{Path: "/secret"}); err != nil {
		t.Fatal(err)
	}
	// The author is always the authenticated actor, even with spoofed metadata.
	forgedMeta := map[string]any{"author": owner.ID, "role": "owner", "space_id": "forged"}
	written := e.writeMeta(t, writer, space.ID, "a09-w", "/secret/plan.md", []byte("plan"), forgedMeta)
	if written.SpaceID != space.ID {
		t.Fatalf("forged space id: %s", written.SpaceID)
	}
	file := e.file(t, writer, space.ID, written.FileID)
	if file.Head.Author != writer.ID {
		t.Fatalf("version author %q, want %q", file.Head.Author, writer.ID)
	}
	if file.Metadata["author"] != owner.ID {
		t.Fatalf("metadata not preserved as inert data: %+v", file.Metadata)
	}

	// The reader can read, list, search and read history.
	mustBytes(t, e.read(t, reader, space.ID, written.VersionID), []byte("plan"), "reader read")
	if _, err := e.store.ListEntries(ctx, reader, space.ID, "", core.ListOptions{}); err != nil {
		t.Fatalf("reader list: %v", err)
	}
	if _, err := e.store.Search(ctx, reader, space.ID, core.SearchInput{Query: "plan"}); err != nil {
		t.Fatalf("reader search: %v", err)
	}
	if _, err := e.store.ListVersions(ctx, reader, space.ID, written.FileID, core.ListOptions{}); err != nil {
		t.Fatalf("reader history: %v", err)
	}

	// The reader cannot write, create folders, move, delete or share.
	_, err := e.store.Write(ctx, reader, space.ID, core.WriteInput{RequestID: "a09-rw", Path: "/no.md", Data: []byte("x"), HasData: true})
	assertCode(t, err, core.ErrForbidden.Code, "reader write")
	_, err = e.store.CreateFolder(ctx, reader, space.ID, core.FolderInput{Path: "/no"})
	assertCode(t, err, core.ErrForbidden.Code, "reader folder")
	fileNow := e.file(t, writer, space.ID, written.FileID)
	rename := "/secret/moved.md"
	_, err = e.store.PatchFile(ctx, reader, space.ID, written.FileID, core.FilePatch{Revision: fileNow.Revision, Path: &rename})
	assertCode(t, err, core.ErrForbidden.Code, "reader patch")
	_, err = e.store.CreateShare(ctx, reader, space.ID, core.ShareInput{FileID: written.FileID, VersionID: written.VersionID, TTLSeconds: 60})
	assertCode(t, err, core.ErrForbidden.Code, "reader share")
	err = e.store.DeleteFile(ctx, reader, space.ID, written.FileID, fileNow.Revision)
	assertCode(t, err, core.ErrForbidden.Code, "reader delete")

	// The outsider sees nothing, not even that the space exists.
	for name, call := range map[string]func() error{
		"get space": func() error { _, err := e.store.GetSpace(ctx, outsider, space.ID); return err },
		"list": func() error { _, err := e.store.ListEntries(ctx, outsider, space.ID, "", core.ListOptions{}); return err },
		"search": func() error {
			_, err := e.store.Search(ctx, outsider, space.ID, core.SearchInput{Query: "plan"})
			return err
		},
		"read": func() error { _, _, err := e.store.ReadVersion(ctx, outsider, space.ID, written.VersionID); return err },
		"write": func() error {
			_, err := e.store.Write(ctx, outsider, space.ID, core.WriteInput{RequestID: "a09-out", Path: "/x.md", Data: []byte("x"), HasData: true})
			return err
		},
		"history": func() error {
			_, err := e.store.ListVersions(ctx, outsider, space.ID, written.FileID, core.ListOptions{})
			return err
		},
	} {
		if err := call(); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("outsider %s: %v", name, err)
		}
	}

	// Ids from another space cannot be used through this space.
	other := e.space(t, owner, "free")
	otherFile := e.write(t, owner, other.ID, "a09-other", "/other.md", []byte("other"))
	_, _, err = e.store.ReadVersion(ctx, owner, space.ID, otherFile.VersionID)
	assertCode(t, err, core.ErrNotFound.Code, "version id confusion")
	_, err = e.store.GetFile(ctx, owner, space.ID, otherFile.FileID)
	assertCode(t, err, core.ErrNotFound.Code, "file id confusion")
	fileNow = e.file(t, writer, space.ID, written.FileID)
	_, err = e.store.Write(ctx, writer, space.ID, core.WriteInput{
		RequestID: "a09-confuse", FileID: written.FileID, BaseVersion: fileNow.Head.ID,
		Source: &core.SourceVersion{SpaceID: other.ID, VersionID: otherFile.VersionID},
	})
	assertCode(t, err, core.ErrNotFound.Code, "source from another space")

	// Metadata cannot grant a role.
	if _, err := e.store.Search(ctx, outsider, space.ID, core.SearchInput{Metadata: map[string]any{"role": "owner"}}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("metadata grant: %v", err)
	}
	t.Logf("A09 space=%s file=%s author=%s roles=owner,writer,reader,outsider", space.ID, written.FileID, file.Head.Author)
}

// A10: cross-space copy needs source read and target write, rechecked in flight.
func TestA10CrossSpaceAuthorization(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	srcOwner := e.actor(t)
	dstOwner := e.actor(t)
	src := e.space(t, srcOwner, "free")
	dst := e.space(t, dstOwner, "free")
	if _, err := e.store.CreateFolder(ctx, srcOwner, src.ID, core.FolderInput{Path: "/secret"}); err != nil {
		t.Fatal(err)
	}

	secret := e.writeMeta(t, srcOwner, src.ID, "a10-src", "/secret/launch.md", []byte("private bytes"),
		map[string]any{"secret": "private-explanation"})

	srcOnly := e.actor(t)
	dstOnly := e.actor(t)
	both := e.actor(t)
	e.grant(t, src.ID, srcOnly.ID, core.RoleReader)
	e.grant(t, dst.ID, dstOnly.ID, core.RoleWriter)
	e.grant(t, src.ID, both.ID, core.RoleReader)
	e.grant(t, dst.ID, both.ID, core.RoleWriter)

	copyInput := func(req, path string) core.WriteInput {
		return core.WriteInput{RequestID: req, Path: path,
			Source: &core.SourceVersion{SpaceID: src.ID, VersionID: secret.VersionID}}
	}

	// Lacking either side is indistinguishable from not found and leaks nothing.
	_, err := e.store.Write(ctx, srcOnly, dst.ID, copyInput("a10-srconly", "/x.md"))
	assertCode(t, err, core.ErrNotFound.Code, "source-reader only")
	if msg := core.Message(err); containsAny(msg, "/secret", "launch.md", "private-explanation", src.ID) {
		t.Fatalf("cross-space error leaks source: %q", msg)
	}
	_, err = e.store.Write(ctx, dstOnly, dst.ID, copyInput("a10-dstonly", "/x.md"))
	assertCode(t, err, core.ErrNotFound.Code, "target-writer only")
	if msg := core.Message(err); containsAny(msg, "/secret", "launch.md", "private-explanation", src.ID) {
		t.Fatalf("cross-space error leaks source: %q", msg)
	}

	ok, err := e.store.Write(ctx, both, dst.ID, copyInput("a10-both", "/copied.md"))
	if err != nil || ok.Hash != secret.Hash {
		t.Fatalf("authorized copy: %+v %v", ok, err)
	}

	// Expired source versions cannot be copied, even with both grants.
	ttl := int64(1)
	expiring, err := e.store.Write(ctx, srcOwner, src.ID, core.WriteInput{
		RequestID: "a10-expiring", Path: "/expiring.md", Data: []byte("short lived"), HasData: true, TTLSeconds: &ttl,
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	_, err = e.store.Write(ctx, both, dst.ID, core.WriteInput{RequestID: "a10-expired-copy", Path: "/expired.md",
		Source: &core.SourceVersion{SpaceID: src.ID, VersionID: expiring.VersionID}})
	assertCode(t, err, core.ErrNotFound.Code, "expired source copy")

	// Revoking source read while the copy holds the bytes must stop the commit.
	gate := &gateBlobs{Blobs: e.blobs, hash: secret.Hash, entered: make(chan struct{}), release: make(chan struct{})}
	gated := core.New(e.pool, gate)
	copyDone := make(chan error, 1)
	go func() {
		_, err := gated.Write(ctx, both, dst.ID, core.WriteInput{
			RequestID: "a10-revoked", Path: "/revoked.md",
			Source: &core.SourceVersion{SpaceID: src.ID, VersionID: secret.VersionID},
		})
		copyDone <- err
	}()
	<-gate.entered
	if err := e.store.RevokeGrant(ctx, src.ID, both.ID); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	err = <-copyDone
	assertCode(t, err, core.ErrNotFound.Code, "revoked in flight")
	if _, err := e.store.ResolveEntry(ctx, dstOwner, dst.ID, "/revoked.md"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("revoked copy left a target file: %v", err)
	}
	t.Logf("A10 source=%s copy=%s revoked-in-flight=blocked", src.ID, ok.FileID)
}

type gateBlobs struct {
	core.Blobs
	hash    string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gateBlobs) Get(ctx context.Context, hash string) ([]byte, error) {
	if hash == g.hash {
		g.once.Do(func() { close(g.entered) })
		<-g.release
	}
	return g.Blobs.Get(ctx, hash)
}

// A11: a copied file is independent of source metadata, shares, expiry and edits.
func TestA11CopyIndependence(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	srcOwner := e.actor(t)
	dstOwner := e.actor(t)
	copier := e.actor(t)
	src := e.space(t, srcOwner, "free")
	dst := e.space(t, dstOwner, "free")
	e.grant(t, src.ID, copier.ID, core.RoleReader)
	e.grant(t, dst.ID, copier.ID, core.RoleWriter)

	v1 := e.writeMeta(t, srcOwner, src.ID, "a11-v1", "/source.md", []byte("stable bytes"),
		map[string]any{"private": "do-not-copy"})
	srcFile := e.file(t, srcOwner, src.ID, v1.FileID)
	if _, err := e.store.PatchFile(ctx, srcOwner, src.ID, v1.FileID, core.FilePatch{
		Revision: srcFile.Revision, ExpiresAt: ptrTime(time.Now().Add(3 * time.Second)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateShare(ctx, srcOwner, src.ID, core.ShareInput{
		FileID: v1.FileID, VersionID: v1.VersionID, TTLSeconds: 60,
	}); err != nil {
		t.Fatal(err)
	}

	copied, err := e.store.Write(ctx, copier, dst.ID, core.WriteInput{
		RequestID: "a11-copy", Path: "/copied.md",
		Source: &core.SourceVersion{SpaceID: src.ID, VersionID: v1.VersionID},
	})
	if err != nil {
		t.Fatal(err)
	}
	file := e.file(t, dstOwner, dst.ID, copied.FileID)
	if len(file.Metadata) != 0 {
		t.Fatalf("target inherited private metadata: %+v", file.Metadata)
	}
	if file.Head.Author != copier.ID {
		t.Fatalf("target author %q, want %q", file.Head.Author, copier.ID)
	}
	if file.ExpiresAt != nil {
		t.Fatalf("target inherited expiry: %v", file.ExpiresAt)
	}
	shares, err := e.store.ListShares(ctx, dstOwner, dst.ID)
	if err != nil || len(shares) != 0 {
		t.Fatalf("target inherited shares: %+v %v", shares, err)
	}
	mustBytes(t, e.read(t, dstOwner, dst.ID, copied.VersionID), []byte("stable bytes"), "copied bytes")

	// A source edit does not affect the copied file.
	if _, err := e.store.Write(ctx, srcOwner, src.ID, core.WriteInput{
		RequestID: "a11-v2", FileID: v1.FileID, BaseVersion: v1.VersionID, Data: []byte("changed source"), HasData: true,
	}); err != nil {
		t.Fatal(err)
	}
	mustBytes(t, e.read(t, dstOwner, dst.ID, copied.VersionID), []byte("stable bytes"), "copy after source edit")

	// Source readers do not gain access to the target.
	srcReader := e.actor(t)
	e.grant(t, src.ID, srcReader.ID, core.RoleReader)
	if _, _, err := e.store.ReadVersion(ctx, srcReader, dst.ID, copied.VersionID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("source reader read the target: %v", err)
	}

	// Expire the source, run GC with no grace, then read the copy again.
	time.Sleep(3200 * time.Millisecond)
	if _, _, err := e.store.ReadVersion(ctx, srcOwner, src.ID, v1.VersionID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired source is still readable: %v", err)
	}
	report, err := e.store.GC(ctx, core.GCInput{DryRun: false, Grace: 0, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	mustBytes(t, e.read(t, dstOwner, dst.ID, copied.VersionID), []byte("stable bytes"), "copy after source GC")
	var blobRows int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM acd.blobs WHERE hash=$1`, copied.Hash).Scan(&blobRows); err != nil {
		t.Fatal(err)
	}
	if blobRows != 1 {
		t.Fatalf("copy duplicated storage: %d blob rows", blobRows)
	}
	t.Logf("A11 copy=%s hash=%s gc_deleted=%d", copied.FileID, copied.Hash, report.Deleted)
}

func ptrTime(t time.Time) *time.Time { return &t }

// A12: shares pin one version and fail after expiry, revocation, deletion and restart.
func TestA12ShareLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.actor(t)
	space := e.space(t, owner, "free")
	v1 := e.write(t, owner, space.ID, "a12-v1", "/shared.md", []byte("pinned v1"))
	v2 := e.update(t, owner, space.ID, "a12-v2", v1.FileID, v1.VersionID, []byte("current v2"))

	first, err := e.store.CreateShare(ctx, owner, space.ID, core.ShareInput{
		FileID: v1.FileID, VersionID: v1.VersionID, TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The token is returned once and only its digest is stored.
	listed, err := e.store.ListShares(ctx, owner, space.ID)
	if err != nil || len(listed) != 1 || listed[0].ID != first.ID {
		t.Fatalf("list shares: %+v %v", listed, err)
	}
	var storedHash string
	if err := e.pool.QueryRow(ctx, `SELECT token_hash FROM acd.shares WHERE id=$1`, first.ID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(first.Token))
	if storedHash != hex.EncodeToString(sum[:]) || storedHash == first.Token {
		t.Fatalf("share token storage: %q", storedHash)
	}

	// Even after v2 exists, the share still serves the pinned v1 bytes.
	download, err := e.store.ReadShared(ctx, first.Token)
	if err != nil {
		t.Fatal(err)
	}
	if download.Version.ID != v1.VersionID || download.Share.ID != first.ID {
		t.Fatalf("pinned share: %+v", download.Version)
	}
	mustBytes(t, download.Data, []byte("pinned v1"), "pinned share bytes")

	// Expiry and revocation are immediate and permanent.
	short, err := e.store.CreateShare(ctx, owner, space.ID, core.ShareInput{
		FileID: v1.FileID, VersionID: v2.VersionID, TTLSeconds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := e.store.ReadShared(ctx, short.Token); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired share: %v", err)
	}
	if err := e.store.RevokeShare(ctx, owner, space.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ReadShared(ctx, first.Token); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("revoked share: %v", err)
	}

	// Deleting the file revokes its shares.
	third, err := e.store.CreateShare(ctx, owner, space.ID, core.ShareInput{
		FileID: v1.FileID, VersionID: v2.VersionID, TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	file := e.file(t, owner, space.ID, v1.FileID)
	if err := e.store.DeleteFile(ctx, owner, space.ID, v1.FileID, file.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.ReadShared(ctx, third.Token); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("share after delete: %v", err)
	}

	// A share survives a service restart (same database and blob directory).
	restarted := newStoreAt(t, e.dir)
	restartFile, err := restarted.Write(ctx, owner, space.ID, core.WriteInput{
		RequestID: "a12-restart-file", Path: "/restart.md", Data: []byte("restart bytes"), HasData: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fourth, err := restarted.CreateShare(ctx, owner, space.ID, core.ShareInput{
		FileID: restartFile.FileID, VersionID: restartFile.VersionID, TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	download, err = restarted.ReadShared(ctx, fourth.Token)
	if err != nil || download.Version.ID != restartFile.VersionID {
		t.Fatalf("share after restart: %+v %v", download.Version, err)
	}
	if err := restarted.RevokeShare(ctx, owner, space.ID, fourth.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ReadShared(ctx, fourth.Token); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("revoked after restart: %v", err)
	}

	// A version that does not belong to the file cannot be shared.
	other := e.write(t, owner, space.ID, "a12-other", "/other.md", []byte("other"))
	_, err = e.store.CreateShare(ctx, owner, space.ID, core.ShareInput{
		FileID: v1.FileID, VersionID: other.VersionID, TTLSeconds: 60,
	})
	assertCode(t, err, core.ErrNotFound.Code, "mismatched share version")
	t.Logf("A12 share=%s pinned=%s restarted=%s", first.ID, v1.VersionID, fourth.ID)
}

// A13: filename/body/metadata search, escaping, prefix boundary and version currency.
func TestA13SearchSemantics(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.actor(t)
	space := e.space(t, owner, "free")
	otherSpace := e.space(t, owner, "free")
	for _, folder := range []string{"/notes", "/other"} {
		if _, err := e.store.CreateFolder(ctx, owner, space.ID, core.FolderInput{Path: folder}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.store.CreateFolder(ctx, owner, otherSpace.ID, core.FolderInput{Path: "/notes"}); err != nil {
		t.Fatal(err)
	}
	alpha := e.writeMeta(t, owner, space.ID, "a13-alpha", "/notes/alpha.md",
		[]byte("the QUICK brown fox 中文搜索 100%_done obsoleteword"), map[string]any{"team": "research", "kind": "note"})
	beta := e.writeMeta(t, owner, space.ID, "a13-beta", "/notes/beta.md",
		[]byte("quick brown"), map[string]any{"team": "other"})
	e.writeMeta(t, owner, space.ID, "a13-gamma", "/other/gamma.md",
		[]byte("中文搜索"), map[string]any{"team": "research"})
	e.write(t, owner, otherSpace.ID, "a13-outsider", "/notes/alpha.md", []byte("the QUICK brown fox 中文搜索 100%_done obsoleteword"))

	search := func(in core.SearchInput) []core.SearchHit {
		t.Helper()
		page, err := e.store.Search(ctx, owner, space.ID, in)
		if err != nil {
			t.Fatalf("search %+v: %v", in, err)
		}
		return page.Hits
	}
	ids := func(hits []core.SearchHit) map[string]bool {
		out := map[string]bool{}
		for _, hit := range hits {
			out[hit.FileID] = true
		}
		return out
	}

	if got := ids(search(core.SearchInput{Query: "quick"})); !got[alpha.FileID] || !got[beta.FileID] || len(got) != 2 {
		t.Fatalf("case-insensitive body search: %+v", got)
	}
	if got := ids(search(core.SearchInput{Query: "alpha"})); !got[alpha.FileID] || len(got) != 1 {
		t.Fatalf("filename search: %+v", got)
	}
	if got := ids(search(core.SearchInput{Query: "中文"})); !got[alpha.FileID] || len(got) != 2 {
		t.Fatalf("short CJK search: %+v", got)
	}
	if got := ids(search(core.SearchInput{Query: "100%_done"})); !got[alpha.FileID] || len(got) != 1 {
		t.Fatalf("literal wildcard search: %+v", got)
	}
	if got := ids(search(core.SearchInput{Query: "brown", Prefix: "/notes"})); !got[alpha.FileID] || !got[beta.FileID] || len(got) != 2 {
		t.Fatalf("prefix boundary: %+v", got)
	}
	if got := ids(search(core.SearchInput{Metadata: map[string]any{"team": "research"}})); !got[alpha.FileID] || len(got) != 2 {
		t.Fatalf("metadata search: %+v", got)
	}
	if got := ids(search(core.SearchInput{Query: "quick"})); len(got) != 2 {
		t.Fatalf("unexpected same-space hits: %+v", got)
	}
	otherHits, err := e.store.Search(ctx, owner, otherSpace.ID, core.SearchInput{Query: "quick"})
	if err != nil || len(otherHits.Hits) != 1 || otherHits.Hits[0].SpaceID != otherSpace.ID {
		t.Fatalf("other space search: %+v %v", otherHits.Hits, err)
	}

	// Updating the file changes what the index reports.
	e.update(t, owner, space.ID, "a13-v2", alpha.FileID, alpha.VersionID, []byte("final text only 中文搜索"))
	if got := ids(search(core.SearchInput{Query: "obsoleteword"})); len(got) != 0 {
		t.Fatalf("old body still indexed: %+v", got)
	}
	hits := search(core.SearchInput{Query: "final"})
	if len(hits) != 1 || hits[0].FileID != alpha.FileID || hits[0].Seq != 2 {
		t.Fatalf("current version not indexed: %+v", hits)
	}
	if hits[0].VersionID == alpha.VersionID {
		t.Fatalf("index returned the old version")
	}

	// Deleted files disappear immediately.
	head := e.file(t, owner, space.ID, beta.FileID)
	if err := e.store.DeleteFile(ctx, owner, space.ID, beta.FileID, head.Revision); err != nil {
		t.Fatal(err)
	}
	if got := ids(search(core.SearchInput{Query: "brown"})); got[beta.FileID] {
		t.Fatalf("deleted file still searchable")
	}
	t.Logf("A13 alpha=%s beta=%s hits=%d", alpha.FileID, beta.FileID, len(hits))
}

// A14: stable pagination, cursor binding and reindex equivalence.
func TestA14PaginationAndReindex(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.actor(t)
	space := e.space(t, owner, "free")
	other := e.space(t, owner, "free")
	if _, err := e.store.CreateFolder(ctx, owner, space.ID, core.FolderInput{Path: "/page"}); err != nil {
		t.Fatal(err)
	}
	const total = 45
	want := map[string]bool{}
	for i := 0; i < total; i++ {
		out := e.write(t, owner, space.ID, "a14-"+randHex(t), "/page/f"+twoDigits(i)+".md", []byte("page needle "+twoDigits(i)))
		want[out.FileID] = true
	}
	folder, err := e.store.ResolveEntry(ctx, owner, space.ID, "/page")
	if err != nil {
		t.Fatal(err)
	}

	var seen []string
	cursor := ""
	for {
		page, err := e.store.ListEntries(ctx, owner, space.ID, folder.ID, core.ListOptions{Cursor: cursor, Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range page.Entries {
			seen = append(seen, entry.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != total {
		t.Fatalf("list pagination: got %d entries", len(seen))
	}
	unique := map[string]bool{}
	for _, id := range seen {
		if unique[id] {
			t.Fatalf("list pagination repeated %s", id)
		}
		unique[id] = true
		if !want[id] {
			t.Fatalf("list pagination returned unexpected %s", id)
		}
	}

	// The cursor is bound to the space and parent.
	page, err := e.store.ListEntries(ctx, owner, space.ID, folder.ID, core.ListOptions{Limit: 5})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("first list page: %+v %v", page, err)
	}
	listCursor := page.NextCursor
	_, err = e.store.ListEntries(ctx, owner, other.ID, "", core.ListOptions{Cursor: listCursor})
	assertCode(t, err, core.ErrInvalid.Code, "cursor in another space")

	// Search pagination covers exactly the same static set.
	var hits []string
	cursor = ""
	for {
		page, err := e.store.Search(ctx, owner, space.ID, core.SearchInput{Query: "needle", Cursor: cursor, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, hit := range page.Hits {
			hits = append(hits, hit.FileID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(hits) != total {
		t.Fatalf("search pagination: got %d hits", len(hits))
	}
	for i, id := range hits {
		if !want[id] {
			t.Fatalf("search hit %d unexpected: %s", i, id)
		}
	}
	if len(unique) != total {
		t.Fatalf("list coverage: %d", len(unique))
	}

	// Cursor type, query and identity mismatches are rejected.
	searchPage, err := e.store.Search(ctx, owner, space.ID, core.SearchInput{Query: "needle", Limit: 5})
	if err != nil || searchPage.NextCursor == "" {
		t.Fatalf("first search page: %+v %v", searchPage, err)
	}
	searchCursor := searchPage.NextCursor
	_, err = e.store.Search(ctx, owner, space.ID, core.SearchInput{Query: "different", Cursor: searchCursor})
	assertCode(t, err, core.ErrInvalid.Code, "cursor with another query")
	_, err = e.store.ListEntries(ctx, owner, space.ID, folder.ID, core.ListOptions{Cursor: searchCursor})
	assertCode(t, err, core.ErrInvalid.Code, "search cursor in list")
	_, err = e.store.Search(ctx, owner, space.ID, core.SearchInput{Query: "needle", Cursor: "not-a-cursor"})
	assertCode(t, err, core.ErrInvalid.Code, "garbage cursor")

	// Reindex does not change the static result set.
	report, err := e.store.Reindex(ctx, space.ID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := e.store.Search(ctx, owner, space.ID, core.SearchInput{Query: "needle", Limit: 200})
	if err != nil || len(after.Hits) != total {
		t.Fatalf("after reindex: %d hits %v", len(after.Hits), err)
	}
	for _, hit := range after.Hits {
		if !want[hit.FileID] {
			t.Fatalf("reindex introduced %s", hit.FileID)
		}
	}
	t.Logf("A14 list=%d hits=%d reindex_scanned=%d updated=%d", len(seen), len(hits), report.Scanned, report.Updated)
}

func twoDigits(i int) string { return fmt.Sprintf("%02d", i) }
