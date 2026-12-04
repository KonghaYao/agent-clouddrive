package acdmigrate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ACD_TEST_DATABASE_URL to run migration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func testSuffix(t *testing.T) string {
	t.Helper()
	var raw [5]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw[:])
}

func execOldFixture(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	q := func(table string) string { return pgx.Identifier{schema, table}.Sanitize() }
	ddl := []string{
		`CREATE SCHEMA ` + pgx.Identifier{schema}.Sanitize(),
		`CREATE TABLE ` + q("artifacts") + ` (
			space text NOT NULL, id text NOT NULL, name text NOT NULL, hash text NOT NULL, author text NOT NULL,
			session_id text NOT NULL, task_id text NOT NULL, created timestamptz NOT NULL DEFAULT now(),
			expires timestamptz, PRIMARY KEY(space,id))`,
		`CREATE TABLE ` + q("shares") + ` (
			token_hash text PRIMARY KEY, space text NOT NULL, artifact_id text NOT NULL, expires timestamptz NOT NULL,
			FOREIGN KEY(space,artifact_id) REFERENCES ` + q("artifacts") + `(space,id))`,
		`CREATE TABLE ` + q("libraries") + ` (space text PRIMARY KEY, folders text[] NOT NULL)`,
		`CREATE TABLE ` + q("files") + ` (
			space text NOT NULL REFERENCES ` + q("libraries") + `(space), id text NOT NULL, path text NOT NULL,
			head text NOT NULL, PRIMARY KEY(space,id), UNIQUE(space,path))`,
		`CREATE TABLE ` + q("versions") + ` (
			space text NOT NULL, id text NOT NULL, file_id text NOT NULL, hash text NOT NULL, author text NOT NULL,
			artifact_id text NOT NULL DEFAULT '', created timestamptz NOT NULL DEFAULT clock_timestamp(),
			body text NOT NULL DEFAULT '', request_id text NOT NULL, fingerprint text NOT NULL,
			PRIMARY KEY(space,id), UNIQUE(space,author,request_id),
			FOREIGN KEY(space,file_id) REFERENCES ` + q("files") + `(space,id))`,
	}
	for _, statement := range ddl {
		if _, err := pool.Exec(context.Background(), statement); err != nil {
			t.Fatalf("fixture ddl: %v", err)
		}
	}
}

type fixture struct {
	schema                   string
	spaceA, spaceB, spaceC   string
	fixedA, workingA, fixedC string
	liveToken, expiredToken  string
	actorsFile               string
	data                     map[string][]byte
	mappings                 map[string]string
}

func putBlob(t *testing.T, blobs *blob.Store, data string) string {
	t.Helper()
	hash, err := blobs.Put(context.Background(), []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if hash != fmt.Sprintf("%x", sha256.Sum256([]byte(data))) {
		t.Fatalf("unexpected hash %s", hash)
	}
	return hash
}

func seedFixture(t *testing.T, pool *pgxpool.Pool, blobs *blob.Store) fixture {
	t.Helper()
	suffix := testSuffix(t)
	f := fixture{
		schema:   "acd_lib_t_" + suffix,
		spaceA:   "alpha-" + suffix,
		spaceB:   "beta-" + suffix,
		spaceC:   "gamma-" + suffix,
		data:     map[string][]byte{},
		mappings: map[string]string{},
	}
	execOldFixture(t, pool, f.schema)
	q := func(table string) string { return pgx.Identifier{f.schema, table}.Sanitize() }
	ctx := context.Background()

	t0 := time.Now().UTC().Add(-10 * time.Hour).Truncate(time.Second)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)
	t4 := t3.Add(time.Hour)
	t5 := t4.Add(time.Hour)
	t6 := t5.Add(time.Hour)

	hashOne := putBlob(t, blobs, "version one\n")
	hashTwo := putBlob(t, blobs, "version two\n")
	hashThree := putBlob(t, blobs, "version three final\n")
	hashDecision := putBlob(t, blobs, "decision\n")
	hashDraft := putBlob(t, blobs, "draft other\n")
	hashExpired := putBlob(t, blobs, "expired bytes\n")
	hashSpaced := putBlob(t, blobs, "spaced bytes\n")
	hashBeta := putBlob(t, blobs, "beta notes\n")
	hashGamma := putBlob(t, blobs, "gamma doc\n")
	f.data[hashOne] = []byte("version one\n")
	f.data[hashThree] = []byte("version three final\n")

	f.liveToken = "live-share-token-" + suffix
	f.expiredToken = "expired-share-token-" + suffix
	liveHash := fmt.Sprintf("%x", sha256.Sum256([]byte(f.liveToken)))
	expiredHash := fmt.Sprintf("%x", sha256.Sum256([]byte(f.expiredToken)))

	mustExec := func(sql string, args ...any) {
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	mustExec(`INSERT INTO `+q("libraries")+`(space,folders) VALUES($1,$2)`, f.spaceA, []string{"/", "/Research", "/Research/Notes", "/Decisions"})
	mustExec(`INSERT INTO `+q("libraries")+`(space,folders) VALUES($1,$2)`, f.spaceC, []string{"/Docs"})

	fileA1 := derivedID("fixture", "file-a1", suffix)
	fileA2 := derivedID("fixture", "file-a2", suffix)
	fileC := derivedID("fixture", "file-c", suffix)
	v1 := derivedID("fixture", "v1", suffix)
	v2 := derivedID("fixture", "v2", suffix)
	v3 := derivedID("fixture", "v3", suffix)
	vc := derivedID("fixture", "vc", suffix)
	artA1 := derivedID("fixture", "art-a1", suffix)
	artA2 := derivedID("fixture", "art-a2", suffix)
	artA3 := derivedID("fixture", "art-a3", suffix)
	artA4 := derivedID("fixture", "art-a4", suffix)
	artB := derivedID("fixture", "art-b", suffix)
	f.mappings = map[string]string{
		"fileA1": fileA1, "fileA2": fileA2, "fileC": fileC,
		"v1": v1, "v2": v2, "v3": v3, "vc": vc,
		"artA1": artA1, "artA2": artA2, "artA3": artA3, "artA4": artA4, "artB": artB,
	}
	mustExec(`INSERT INTO `+q("files")+`(space,id,path,head) VALUES($1,$2,'/Research/a.md',$3)`, f.spaceA, fileA1, v3)
	mustExec(`INSERT INTO `+q("files")+`(space,id,path,head) VALUES($1,$2,'/Decisions/b.txt',$3)`, f.spaceA, fileA2, derivedID("fixture", "v4", suffix))
	mustExec(`INSERT INTO `+q("files")+`(space,id,path,head) VALUES($1,$2,'/Docs/c.md',$3)`, f.spaceC, fileC, vc)

	insertVersion := func(space, id, file, hash, author, artifact string, created time.Time, body, request, fingerprint string) {
		mustExec(`INSERT INTO `+q("versions")+`(space,id,file_id,hash,author,artifact_id,created,body,request_id,fingerprint)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, space, id, file, hash, author, artifact, created, body, request, fingerprint)
	}
	insertVersion(f.spaceA, v1, fileA1, hashOne, "alice", artA1, t1, "version one", "req-a1", "fp-a1")
	insertVersion(f.spaceA, v2, fileA1, hashTwo, "alice", "", t2, "version two", "req-a2", "fp-a2")
	insertVersion(f.spaceA, v3, fileA1, hashThree, "bob", "", t3, "version three final", "req-a3", "fp-a3")
	v4 := derivedID("fixture", "v4", suffix)
	insertVersion(f.spaceA, v4, fileA2, hashDecision, "alice", "", t4, "decision", "req-a4", "fp-a4")
	insertVersion(f.spaceC, vc, fileC, hashGamma, "dave", "", t6, "gamma doc", "req-c1", "fp-c1")

	insertArtifact := func(space, id, name, hash, author, session, task string, created time.Time, expires *time.Time) {
		mustExec(`INSERT INTO `+q("artifacts")+`(space,id,name,hash,author,session_id,task_id,created,expires)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, space, id, name, hash, author, session, task, created, expires)
	}
	future := t6.Add(48 * time.Hour)
	past := t0.Add(-time.Hour)
	insertArtifact(f.spaceA, artA1, "draft.md", hashOne, "alice", "session-a", "task-a", t0, nil)
	insertArtifact(f.spaceA, artA2, "draft.md", hashDraft, "bob", "session-a", "task-b", t0.Add(30*time.Minute), &future)
	insertArtifact(f.spaceA, artA3, "expired.bin", hashExpired, "bob", "session-a", "task-c", t0, &past)
	insertArtifact(f.spaceA, artA4, "  spaced  ", hashSpaced, "alice", "session-a", "task-d", t0.Add(45*time.Minute), nil)
	insertArtifact(f.spaceB, artB, "notes.md", hashBeta, "carol", "session-b", "task-e", t5, nil)

	mustExec(`INSERT INTO `+q("shares")+`(token_hash,space,artifact_id,expires) VALUES($1,$2,$3,$4)`,
		liveHash, f.spaceA, artA1, future)
	mustExec(`INSERT INTO `+q("shares")+`(token_hash,space,artifact_id,expires) VALUES($1,$2,$3,$4)`,
		expiredHash, f.spaceA, artA3, past)

	actors := []map[string]any{
		{"space": f.spaceA, "id": "alice", "write": true},
		{"space": f.spaceA, "id": "bob", "write": false},
		{"space": f.spaceB, "id": "carol", "write": true},
	}
	raw, err := json.Marshal(actors)
	if err != nil {
		t.Fatal(err)
	}
	actorPath := filepath.Join(t.TempDir(), "actors.json")
	if err := os.WriteFile(actorPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f.actorsFile = actorPath
	f.fixedA, f.workingA = targetSpaceIDs(f.spaceA, true)
	f.fixedC, _ = targetSpaceIDs(f.spaceC, false)
	return f
}

func findSpace(t *testing.T, report Report, source string) SpaceReport {
	t.Helper()
	for _, sr := range report.Spaces {
		if sr.Source == source {
			return sr
		}
	}
	t.Fatalf("space %s missing from report", source)
	return SpaceReport{}
}

func TestMigrateLibraryEndToEnd(t *testing.T) {
	pool := testPool(t)
	blobs, err := blob.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := seedFixture(t, pool, blobs)
	ctx := context.Background()

	// Dry-run must not create any target state.
	report, err := Run(ctx, pool, blobs, Options{SourceSchema: f.schema, ActorsFile: f.actorsFile})
	if err != nil {
		t.Fatalf("dry-run: %v (report errors: %v)", err, report.Errors)
	}
	if report.Inventory.Libraries != 2 || report.Inventory.Files != 3 || report.Inventory.Versions != 5 {
		t.Fatalf("unexpected inventory: %+v", report.Inventory)
	}
	if report.Inventory.Artifacts != 5 || report.Inventory.LiveShares != 1 {
		t.Fatalf("unexpected artifact inventory: %+v", report.Inventory)
	}
	if countSpaces(t, pool, f) != 0 {
		t.Fatal("dry-run created target spaces")
	}

	report, err = Run(ctx, pool, blobs, Options{Apply: true, SourceSchema: f.schema, ActorsFile: f.actorsFile})
	if err != nil {
		t.Fatalf("apply: %v (report errors: %v)", err, report.Errors)
	}
	srA := findSpace(t, report, f.spaceA)
	if srA.Status != "applied" || srA.TargetFixed != f.fixedA || srA.TargetWork != f.workingA {
		t.Fatalf("space A report: %+v", srA)
	}
	if len(srA.Files) != 2 || len(srA.Artifacts) != 4 || len(srA.Shares) != 1 || len(srA.Grants) != 4 {
		t.Fatalf("space A mapping counts: files=%d artifacts=%d shares=%d grants=%d",
			len(srA.Files), len(srA.Artifacts), len(srA.Shares), len(srA.Grants))
	}
	srB := findSpace(t, report, f.spaceB)
	if srB.Status != "applied" || srB.TargetFixed != "" || srB.TargetWork == "" {
		t.Fatalf("space B report: %+v", srB)
	}
	srC := findSpace(t, report, f.spaceC)
	if srC.Status != "applied" || srC.TargetFixed != f.fixedC || srC.TargetWork != "" {
		t.Fatalf("space C report: %+v", srC)
	}

	// Source data is untouched.
	var sourceVersions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{f.schema, "versions"}.Sanitize()).Scan(&sourceVersions); err != nil {
		t.Fatal(err)
	}
	if sourceVersions != 5 {
		t.Fatalf("source versions changed: %d", sourceVersions)
	}

	// Fixed space structure, head and version ordering.
	var mode string
	var folders []string
	if err := pool.QueryRow(ctx, `SELECT mode,explicit_folders FROM acd.spaces WHERE id=$1`, f.fixedA).Scan(&mode, &folders); err != nil {
		t.Fatal(err)
	}
	if mode != "fixed" || len(folders) != 4 {
		t.Fatalf("fixed space mode=%s folders=%v", mode, folders)
	}
	fileA1 := f.mappings["fileA1"]
	var headSeq int64
	var path string
	if err := pool.QueryRow(ctx, `SELECT e.path,v.seq FROM acd.entries e JOIN acd.files f ON f.entry_id=e.id
		JOIN acd.versions v ON v.space_id=f.space_id AND v.id=f.head_version_id WHERE e.id=$1`, fileA1).
		Scan(&path, &headSeq); err != nil {
		t.Fatal(err)
	}
	if path != "/Research/a.md" || headSeq != 3 {
		t.Fatalf("head path=%s seq=%d", path, headSeq)
	}
	rows, err := pool.Query(ctx, `SELECT id,seq,blob_hash,author FROM acd.versions WHERE space_id=$1 AND file_id=$2 ORDER BY seq`, f.fixedA, fileA1)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for rows.Next() {
		var id, hash, author string
		var seq int64
		if err := rows.Scan(&id, &seq, &hash, &author); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, seq)
		if seq == 1 && (id != f.mappings["v1"] || author != "alice" || hash == "") {
			t.Fatalf("v1 was not preserved: id=%s author=%s", id, author)
		}
	}
	rows.Close()
	if len(seqs) != 3 || seqs[0] != 1 || seqs[1] != 2 || seqs[2] != 3 {
		t.Fatalf("version sequence: %v", seqs)
	}

	// Core reads see the migrated bytes, search only indexes the head.
	store := core.New(pool, blobs)
	alice := core.Principal{ID: "alice"}
	version, data, err := store.ReadVersion(ctx, alice, f.fixedA, f.mappings["v1"])
	if err != nil {
		t.Fatalf("read v1: %v", err)
	}
	if string(data) != "version one\n" || version.Author != "alice" {
		t.Fatalf("v1 data=%q author=%s", data, version.Author)
	}
	page, err := store.Search(ctx, alice, f.fixedA, core.SearchInput{Query: "final"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Hits) != 1 || page.Hits[0].VersionID != f.mappings["v3"] {
		t.Fatalf("search final: %+v", page.Hits)
	}
	page, err = store.Search(ctx, alice, f.fixedA, core.SearchInput{Query: "version one"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Hits) != 0 {
		t.Fatalf("search found superseded text: %+v", page.Hits)
	}

	// Working space: per-id directories, sanitized names, expiry preserved.
	beta := core.Principal{ID: "carol"}
	entry, err := store.ResolveEntry(ctx, alice, f.workingA, "/"+f.mappings["artA1"]+"/draft.md")
	if err != nil {
		t.Fatalf("resolve artifact A1: %v", err)
	}
	if entry.File == nil || entry.File.Hash == "" {
		t.Fatalf("artifact A1 has no head: %+v", entry)
	}
	if _, err := store.ResolveEntry(ctx, alice, f.workingA, "/"+f.mappings["artA4"]+"/spaced"); err != nil {
		t.Fatalf("sanitized artifact name: %v", err)
	}
	if _, err := store.ResolveEntry(ctx, alice, f.workingA, "/"+f.mappings["artA3"]+"/expired.bin"); core.Code(err) != "not_found" {
		t.Fatalf("expired artifact should be hidden, got %v", err)
	}
	_, workingB := targetSpaceIDs(f.spaceB, true)
	if _, err := store.ResolveEntry(ctx, beta, workingB, "/"+f.mappings["artB"]+"/notes.md"); err != nil {
		t.Fatalf("working-only space is not readable by its actor: %v", err)
	}

	// Live share resolves to the pinned working version; expired share stays dead.
	download, err := store.ReadShared(ctx, f.liveToken)
	if err != nil {
		t.Fatalf("read live share: %v", err)
	}
	artifactAVersion := ""
	for _, am := range srA.Artifacts {
		if am.SourceID == f.mappings["artA1"] {
			artifactAVersion = am.TargetVer
		}
	}
	if artifactAVersion == "" {
		t.Fatal("artifact A1 mapping missing")
	}
	if download.Share.VersionID != artifactAVersion || string(download.Data) != "version one\n" {
		t.Fatalf("live share version=%s want=%s data=%q", download.Share.VersionID, artifactAVersion, download.Data)
	}
	if _, err := store.ReadShared(ctx, f.expiredToken); core.Code(err) != "not_found" {
		t.Fatalf("expired share revived: %v", err)
	}

	// Grants, request export and completion state.
	assertGrant(t, pool, f.fixedA, "alice", "writer")
	assertGrant(t, pool, f.workingA, "alice", "writer")
	assertGrant(t, pool, f.fixedA, "bob", "reader")
	assertGrant(t, pool, f.workingA, "bob", "reader")
	assertGrant(t, pool, workingB, "carol", "writer")
	var exports int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.legacy_requests WHERE source_space=$1`, f.spaceA).Scan(&exports); err != nil {
		t.Fatal(err)
	}
	if exports != 4 {
		t.Fatalf("legacy request exports: %d", exports)
	}

	// Verify passes and a second apply is a no-op.
	report, err = Run(ctx, pool, blobs, Options{Verify: true, SourceSchema: f.schema, ActorsFile: f.actorsFile})
	if err != nil {
		t.Fatalf("verify: %v (errors: %v)", err, report.Errors)
	}
	for _, sr := range report.Spaces {
		if sr.Status != "verified" {
			t.Fatalf("space %s verify status %s: %v", sr.Source, sr.Status, sr.Errors)
		}
	}
	entriesBefore := countEntries(t, pool, f.fixedA)
	report, err = Run(ctx, pool, blobs, Options{Apply: true, SourceSchema: f.schema, ActorsFile: f.actorsFile})
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	for _, sr := range report.Spaces {
		if sr.Status != "skipped" {
			t.Fatalf("space %s was not skipped on rerun: %s", sr.Source, sr.Status)
		}
	}
	if after := countEntries(t, pool, f.fixedA); after != entriesBefore {
		t.Fatalf("rerun changed entry count %d -> %d", entriesBefore, after)
	}
}

func countSpaces(t *testing.T, pool *pgxpool.Pool, f fixture) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM acd.spaces WHERE id = ANY($1)`,
		[]string{f.fixedA, f.workingA, f.fixedC}).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func countEntries(t *testing.T, pool *pgxpool.Pool, space string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM acd.entries WHERE space_id=$1`, space).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertGrant(t *testing.T, pool *pgxpool.Pool, space, actor, role string) {
	t.Helper()
	var actual string
	if err := pool.QueryRow(context.Background(), `SELECT role FROM acd.grants WHERE space_id=$1 AND actor_id=$2`, space, actor).Scan(&actual); err != nil {
		t.Fatalf("grant %s/%s: %v", space, actor, err)
	}
	if actual != role {
		t.Fatalf("grant %s/%s = %s, want %s", space, actor, actual, role)
	}
}

func TestMigrateLibraryCorruptBlobBlocksSpace(t *testing.T) {
	pool := testPool(t)
	dir := t.TempDir()
	blobs, err := blob.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := seedFixture(t, pool, blobs)
	hash := putBlob(t, blobs, "corrupt me\n")
	if err := os.WriteFile(filepath.Join(dir, hash), []byte("wrong content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	q := pgx.Identifier{f.schema, "versions"}.Sanitize()
	if _, err := pool.Exec(ctx, `INSERT INTO `+q+`(space,id,file_id,hash,author,created,body,request_id,fingerprint)
		VALUES($1,$2,$3,$4,'alice',now(),'broken','req-broken','fp-broken')`,
		f.spaceA, derivedID("fixture", "broken", f.spaceA), f.mappings["fileA1"], hash); err != nil {
		t.Fatal(err)
	}
	report, err := Run(ctx, pool, blobs, Options{Apply: true, SourceSchema: f.schema})
	if err == nil {
		t.Fatalf("corrupt blob did not block the migration: %+v", report)
	}
	if countSpaces(t, pool, f) != 0 {
		t.Fatal("corrupt source produced target spaces")
	}
	var states int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.migration_state WHERE source_space = ANY($1)`,
		[]string{f.spaceA, f.spaceB, f.spaceC}).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if states != 0 {
		t.Fatalf("failed migration left %d state rows", states)
	}
}

func TestMigrateLibraryConcurrentInstances(t *testing.T) {
	pool := testPool(t)
	blobs, err := blob.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := seedFixture(t, pool, blobs)
	ctx := context.Background()
	type result struct {
		report Report
		err    error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			report, err := Run(ctx, pool, blobs, Options{Apply: true, SourceSchema: f.schema, ActorsFile: f.actorsFile})
			results <- result{report, err}
		}()
	}
	applied, skipped := 0, 0
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err != nil {
			t.Fatalf("concurrent apply: %v (%v)", got.err, got.report.Errors)
		}
		for _, sr := range got.report.Spaces {
			switch sr.Status {
			case "applied":
				applied++
			case "skipped":
				skipped++
			}
		}
	}
	if applied != 3 || skipped != 3 {
		t.Fatalf("applied=%d skipped=%d, want 3 and 3", applied, skipped)
	}
	if count := countEntries(t, pool, f.fixedA); count != 6 {
		t.Fatalf("fixed space has %d entries, want 6", count)
	}
	var duplicates int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM (
		SELECT space_id,path FROM acd.entries GROUP BY space_id,path HAVING count(*) > 1) d`).Scan(&duplicates); err != nil {
		t.Fatal(err)
	}
	if duplicates != 0 {
		t.Fatalf("duplicate entries: %d", duplicates)
	}
}
