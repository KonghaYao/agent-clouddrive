package core

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaV1 string

type migration struct {
	version int
	body    string
}

// Migrations are append-only. Never edit an applied migration; add a new one.
var migrations = []migration{{version: 1, body: schemaV1}}

// Migrate applies missing schema versions exactly once. An advisory lock
// serializes concurrent first starts. A started write transaction never sees
// repeated DDL because already-applied versions are skipped without touching
// tables or indexes.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(842114977)`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS acd`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS acd.schema_migrations (
		version integer PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT clock_timestamp())`); err != nil {
		return err
	}
	var current int
	if err = tx.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM acd.schema_migrations`).Scan(&current); err != nil {
		return err
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if _, err = tx.Exec(ctx, m.body); err != nil {
			return fmt.Errorf("apply schema version %d: %w", m.version, err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO acd.schema_migrations(version) VALUES($1)`, m.version); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SchemaVersion returns the highest applied schema version.
func SchemaVersion(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (int, error) {
	var version int
	err := q.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM acd.schema_migrations`).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return version, err
}
