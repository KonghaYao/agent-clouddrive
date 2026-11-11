package bff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/migrate"
	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresStoreHashesSessionsAndPrunesExpired(t *testing.T) {
	dsn := os.Getenv("DRIVE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DRIVE_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	schema := fmt.Sprintf("bff_sessions_%d", time.Now().UnixNano())
	base, e := pgxpool.New(ctx, dsn)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); e != nil {
		base.Close()
		t.Fatal(e)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	cfg, e := pgxpool.ParseConfig(dsn)
	if e != nil {
		t.Fatal(e)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = migrate.Apply(ctx, pool, "../../db/migrations"); e != nil {
		t.Fatal(e)
	}
	store, e := NewPostgresStore(pool)
	if e != nil {
		t.Fatal(e)
	}
	rawID := "browser-session-id"
	hash := sha256.Sum256([]byte(rawID))
	now := time.Now().UTC()
	session := Session{
		Hash: hash[:], Issuer: "https://idp.test/oidc", Subject: "user-1",
		AccessTokenEnc: []byte("encrypted-access"), RefreshTokenEnc: []byte("encrypted-refresh"),
		IDTokenEnc: []byte("encrypted-id"),
		CSRFHash:   bytes.Repeat([]byte{7}, 32), ExpiresAt: now.Add(time.Hour), AccessExpiresAt: now.Add(5 * time.Minute),
	}
	if e = store.Create(ctx, session); e != nil {
		t.Fatal(e)
	}
	var storedHash, storedAccess, storedIDToken []byte
	if e = pool.QueryRow(ctx, `SELECT session_hash, access_token_enc, id_token_enc FROM bff_sessions WHERE session_hash=$1`, hash[:]).Scan(&storedHash, &storedAccess, &storedIDToken); e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(storedHash, hash[:]) || bytes.Equal(storedHash, []byte(rawID)) || !bytes.Equal(storedAccess, []byte("encrypted-access")) || !bytes.Equal(storedIDToken, []byte("encrypted-id")) {
		t.Fatal("session ID/token storage is not hashed/encrypted")
	}
	loaded, e := store.Get(ctx, hash[:])
	if e != nil || loaded.Subject != "user-1" || !bytes.Equal(loaded.CSRFHash, session.CSRFHash) {
		t.Fatalf("session load failed: %+v %v", loaded, e)
	}
	updated, e := store.UpdateLocked(ctx, hash[:], func(current Session) (Session, error) {
		current.AccessTokenEnc = []byte("rotated-access")
		current.RefreshTokenEnc = []byte("rotated-refresh")
		current.IDTokenEnc = []byte("rotated-id")
		current.AccessExpiresAt = now.Add(2 * time.Hour)
		return current, nil
	})
	if e != nil || !bytes.Equal(updated.AccessTokenEnc, []byte("rotated-access")) {
		t.Fatalf("locked update failed: %+v %v", updated, e)
	}
	reloaded, e := store.Get(ctx, hash[:])
	if e != nil || !bytes.Equal(reloaded.AccessTokenEnc, []byte("rotated-access")) || !bytes.Equal(reloaded.RefreshTokenEnc, []byte("rotated-refresh")) ||
		!bytes.Equal(reloaded.IDTokenEnc, []byte("rotated-id")) {
		t.Fatalf("rotated tokens not persisted: %+v %v", reloaded, e)
	}
	if e = store.Delete(ctx, hash[:]); e != nil {
		t.Fatal(e)
	}
	if _, e = store.Get(ctx, hash[:]); !errors.Is(e, ports.ErrNotFound) {
		t.Fatalf("deleted session still readable: %v", e)
	}

	second := session
	expiredHash := sha256.Sum256([]byte("expired-session"))
	second.Hash = expiredHash[:]
	if e = store.Create(ctx, second); e != nil {
		t.Fatal(e)
	}
	if _, e = pool.Exec(ctx, `UPDATE bff_sessions SET created_at=now()-interval '2 hours', expires_at=now()-interval '1 minute', access_expires_at=now()-interval '1 minute' WHERE session_hash=$1`, second.Hash); e != nil {
		t.Fatal(e)
	}
	if _, e = store.Get(ctx, second.Hash); !errors.Is(e, ports.ErrNotFound) {
		t.Fatalf("expired session readable: %v", e)
	}
	var remaining int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM bff_sessions WHERE session_hash=$1`, second.Hash).Scan(&remaining); e != nil {
		t.Fatal(e)
	}
	if remaining != 0 {
		t.Fatal("expired session was not cleaned up on read")
	}
}
