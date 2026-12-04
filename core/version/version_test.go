package version_test

import (
	"errors"
	"os"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/version"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAppendRollbackKeepsOldHead(t *testing.T) {
	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ACD_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = core.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	c := version.Change{Path: "/notes.md", Author: "writer", Hash: "hash1", RequestID: "first", Fingerprint: "fp1"}
	if err = tx.QueryRow(ctx, `INSERT INTO acd_library.libraries(space,folders)
 VALUES(gen_random_uuid()::text,ARRAY['/']) RETURNING space`).Scan(&c.Space); err != nil {
		t.Fatal(err)
	}
	original, err := version.Append(ctx, tx, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = version.Append(ctx, tx, c); !errors.Is(err, version.ErrConflict) {
		t.Fatalf("duplicate create: %v", err)
	}
	c.BaseVersion = original.ID
	c.Hash = "hash2"
	c.RequestID = "second"
	c.Fingerprint = "fp2"
	edit, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next, err := version.Append(ctx, edit, c)
	if err != nil || next.ID == original.ID || next.FileID != original.FileID {
		t.Fatalf("edit %+v: %v", next, err)
	}
	if err = edit.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var head string
	var count int
	if err = tx.QueryRow(ctx, `SELECT head,(SELECT count(*) FROM acd_library.versions WHERE space=$1)
 FROM acd_library.files WHERE space=$1 AND id=$2`, c.Space, original.FileID).Scan(&head, &count); err != nil {
		t.Fatal(err)
	}
	if head != original.ID || count != 1 {
		t.Fatalf("after rollback head=%q versions=%d", head, count)
	}
}
