package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMigrateConcurrentFreshDatabase(t *testing.T) {
	dsn := os.Getenv("ACD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ACD_TEST_DATABASE_URL to run schema migration tests")
	}
	ctx := context.Background()
	base, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	adminCfg := base.Copy()
	adminCfg.ConnConfig.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, adminCfg.ConnConfig)
	if err != nil {
		t.Skipf("cannot reach the postgres maintenance database: %v", err)
	}
	defer admin.Close(context.Background())

	var raw [5]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	name := "acd_schema_" + hex.EncodeToString(raw[:])
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{name}.Sanitize()); err != nil {
		if pgErr, ok := err.(*pgconn.PgError); ok && pgErr.Code == "42501" {
			t.Skip("test role cannot create databases")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`)
	})

	const instances = 8
	start := make(chan struct{})
	errs := make(chan error, instances)
	var wg sync.WaitGroup
	for i := 0; i < instances; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg := base.Copy()
			cfg.ConnConfig.Database = name
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				errs <- err
				return
			}
			defer pool.Close()
			<-start
			errs <- Migrate(ctx, pool)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent migrate: %v", err)
		}
	}

	cfg := base.Copy()
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	version, err := SchemaVersion(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if version != migrations[len(migrations)-1].version {
		t.Fatalf("schema version %d", version)
	}
	var migrationsRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.schema_migrations`).Scan(&migrationsRows); err != nil {
		t.Fatal(err)
	}
	if migrationsRows != len(migrations) {
		t.Fatalf("schema_migrations rows = %d", migrationsRows)
	}
	var entriesExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('acd.entries') IS NOT NULL`).Scan(&entriesExists); err != nil || !entriesExists {
		t.Fatalf("acd.entries missing: %v", err)
	}

	// A restart while a write transaction is open must not replay DDL or block
	// on the writer.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO acd.spaces(id,name,mode) VALUES($1,'restart test','free')`, "restart-"+name); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- Migrate(ctx, pool) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("migrate during open write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("migrate blocked on an open write transaction")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}
