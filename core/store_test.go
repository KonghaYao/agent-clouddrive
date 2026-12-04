package core

import (
	"context"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"testing"
	"time"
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
	if err = Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	b, err := blob.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(pool, b)
}
func TestSearchScopeAndHead(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	a := Actor{newID(), "writer", true}
	if err := s.InitLibrary(ctx, a, []string{"/资料"}); err != nil {
		t.Fatal(err)
	}
	in := WriteInput{Path: "/资料/RoadMap.md", RequestID: newID(), Data: []byte("北京研究 10%_!")}
	v, err := s.Write(ctx, a, in)
	if err != nil {
		t.Fatal(err)
	}
	check := func(actor Actor, q string, n int) {
		t.Helper()
		r, e := s.Search(ctx, actor, q)
		if e != nil || len(r) != n {
			t.Fatalf("%q got %v %v", q, r, e)
		}
	}
	check(a, "北京", 1)
	check(a, "roadmap", 1)
	check(a, "%_!", 1)
	check(a, "研究_", 0)
	check(Actor{newID(), a.ID, true}, "北京", 0)
	in.BaseVersion = v.ID
	in.RequestID = newID()
	in.Data = []byte("上海")
	if _, err = s.Write(ctx, a, in); err != nil {
		t.Fatal(err)
	}
	check(a, "北京", 0)
	check(a, "上海", 1)
}

// A rolling restart must not wait on a writer holding table locks.
func TestMigrateDuringWrite(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, "LOCK TABLE acd_library.files IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	if err = Migrate(ctx, s.db); err != nil {
		t.Fatal(err)
	}
}
