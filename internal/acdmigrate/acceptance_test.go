package acdmigrate

import (
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A21: a migrated target survives a database dump/restore plus a blob-directory
// copy, still verifies, and resuming does not duplicate anything.
func TestA21BackupRestoreAndResume(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	dir := t.TempDir()
	blobs, err := blob.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := seedFixture(t, pool, blobs)
	if _, err := Run(ctx, pool, blobs, Options{Apply: true, SourceSchema: f.schema, ActorsFile: f.actorsFile}); err != nil {
		t.Fatalf("initial apply: %v", err)
	}
	before := targetCounts(t, pool, f)
	if before.Spaces == 0 || before.Versions == 0 {
		t.Fatalf("empty migration: %+v", before)
	}

	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	adminDSN, restoreDSN, dbName := restoreTargets(t, dsn)
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	defer conn.Close(ctx)
	quoted := pgx.Identifier{dbName}.Sanitize()
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), adminDSN)
		if err == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)")
			_ = c.Close(context.Background())
		}
	})

	// Back up the whole database and the blob directory.
	dump := filepath.Join(t.TempDir(), "backup.dump")
	dumpCmd := exec.Command("pg_dump", "--no-owner", "--no-privileges", "--format=custom", "--file", dump, dsn)
	if out, err := dumpCmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_dump: %v: %s", err, out)
	}
	restoreDir := t.TempDir()
	copyBlobDir(t, dir, restoreDir)

	// Restore into a fresh database.
	restoreCmd := exec.Command("pg_restore", "--no-owner", "--no-privileges", "--exit-on-error", "--dbname", restoreDSN, dump)
	if out, err := restoreCmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_restore: %v: %s", err, out)
	}

	restoredPool, err := pgxpool.New(ctx, restoreDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restoredPool.Close)
	restoredBlobs, err := blob.New(restoreDir)
	if err != nil {
		t.Fatal(err)
	}

	// The restored copy passes verification against the source schema.
	report, err := Run(ctx, restoredPool, restoredBlobs, Options{Verify: true, SourceSchema: f.schema, ActorsFile: f.actorsFile})
	if err != nil {
		t.Fatalf("verify restored: %v (%v)", err, report.Errors)
	}
	verified := 0
	for _, sr := range report.Spaces {
		if sr.Status == "verified" {
			verified++
		}
	}
	if verified != 3 {
		t.Fatalf("restored verify: %d spaces verified: %+v", verified, report.Spaces)
	}

	after := targetCounts(t, restoredPool, f)
	if after != before {
		t.Fatalf("restore changed counts: before=%+v after=%+v", before, after)
	}

	// Resuming on the restored target is a no-op, not a duplicate insert.
	report, err = Run(ctx, restoredPool, restoredBlobs, Options{Apply: true, Resume: true, SourceSchema: f.schema, ActorsFile: f.actorsFile})
	if err != nil {
		t.Fatalf("resume: %v (%v)", err, report.Errors)
	}
	for _, sr := range report.Spaces {
		if sr.Status != "skipped" {
			t.Fatalf("resume applied %s again: %s", sr.Source, sr.Status)
		}
	}
	if again := targetCounts(t, restoredPool, f); again != before {
		t.Fatalf("resume changed counts: %+v -> %+v", before, again)
	}
	t.Logf("A21 backup=%s restored=%s spaces=%d entries=%d versions=%d verified=%d",
		dbName, dump, before.Spaces, before.Entries, before.Versions, verified)
}

type counts struct{ Spaces, Entries, Versions int }

func targetCounts(t *testing.T, pool *pgxpool.Pool, f fixture) counts {
	t.Helper()
	ctx := context.Background()
	_, workingB := targetSpaceIDs(f.spaceB, true)
	ids := []string{f.fixedA, f.workingA, workingB, f.fixedC}
	var c counts
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.spaces WHERE id = ANY($1)`, ids).Scan(&c.Spaces); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.entries WHERE space_id = ANY($1)`, ids).Scan(&c.Entries); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.versions WHERE space_id = ANY($1)`, ids).Scan(&c.Versions); err != nil {
		t.Fatal(err)
	}
	return c
}

// restoreTargets derives a throwaway database name from the test DSN.
func restoreTargets(t *testing.T, dsn string) (adminDSN, restoreDSN, name string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse test DSN: %v", err)
	}
	name = "acd_restore_" + testSuffix(t)
	admin := *u
	admin.Path = "/postgres"
	restore := *u
	restore.Path = "/" + name
	return admin.String(), restore.String(), name
}

func copyBlobDir(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		in, err := os.Open(filepath.Join(src, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.OpenFile(filepath.Join(dst, entry.Name()), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			in.Close()
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			in.Close()
			out.Close()
			t.Fatal(err)
		}
		in.Close()
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
