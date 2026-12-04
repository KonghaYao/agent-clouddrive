package core

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

const MaxBytes = 16 << 20

//go:embed schema.sql
var schema string

// Migrate serializes concurrent first starts and never touches legacy tables.
func Migrate(ctx context.Context, db *pgxpool.Pool) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(719240102)"); err != nil {
		return err
	}
	// Replaying CREATE INDEX IF NOT EXISTS still takes table locks. A
	// second instance starting during a write must skip already applied DDL.
	var initialized bool
	if err = tx.QueryRow(ctx, "SELECT to_regclass('acd_library.schema_migrations') IS NOT NULL").Scan(&initialized); err != nil {
		return err
	}
	if initialized {
		var current int
		if err = tx.QueryRow(ctx, "SELECT max(version) FROM acd_library.schema_migrations").Scan(&current); err != nil {
			return err
		}
		if current != 1 {
			return fmt.Errorf("unsupported Library schema version %d", current)
		}
		return tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, schema); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func newID() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func checkActor(a Actor, write bool) error {
	for _, s := range []string{a.Space, a.ID} {
		if len(s) > 128 || strings.TrimSpace(s) == "" || strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
			return ErrForbidden
		}
	}
	if write && !a.Write {
		return ErrForbidden
	}
	return nil
}

// Valid reports whether the identity can be used for scoped reads.
func (a Actor) Valid() bool { return checkActor(a, false) == nil }
