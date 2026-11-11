package bff

import (
	"context"
	"errors"

	"github.com/agentclouddrive/agent-clouddrive/internal/dbgen"
	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore persists only hashed browser session IDs and encrypted tokens.
type PostgresStore struct {
	db *pgxpool.Pool
}

func NewPostgresStore(db *pgxpool.Pool) (*PostgresStore, error) {
	if db == nil {
		return nil, ports.ErrInvalid
	}
	return &PostgresStore{db: db}, nil
}

func (p *PostgresStore) Create(ctx context.Context, session Session) error {
	if len(session.Hash) != 32 || len(session.CSRFHash) != 32 || session.Issuer == "" || session.Subject == "" ||
		len(session.AccessTokenEnc) == 0 || session.ExpiresAt.IsZero() || session.AccessExpiresAt.IsZero() {
		return ports.ErrInvalid
	}
	return dbgen.New(p.db).CreateBFFSession(ctx, dbgen.CreateBFFSessionParams{
		SessionHash:     session.Hash,
		Issuer:          session.Issuer,
		Subject:         session.Subject,
		OrganizationID:  nullableText(session.OrganizationID),
		AccessTokenEnc:  session.AccessTokenEnc,
		RefreshTokenEnc: session.RefreshTokenEnc,
		IDTokenEnc:      session.IDTokenEnc,
		CsrfHash:        session.CSRFHash,
		ExpiresAt:       pgtype.Timestamptz{Time: session.ExpiresAt.UTC(), Valid: true},
		AccessExpiresAt: pgtype.Timestamptz{Time: session.AccessExpiresAt.UTC(), Valid: true},
	})
}

func nullableText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func sessionFromRow(row dbgen.BffSession) (Session, error) {
	if !row.ExpiresAt.Valid || !row.AccessExpiresAt.Valid {
		return Session{}, ports.ErrIntegrity
	}
	organizationID := ""
	if row.OrganizationID != nil {
		organizationID = *row.OrganizationID
	}
	return Session{
		Hash:            row.SessionHash,
		Issuer:          row.Issuer,
		Subject:         row.Subject,
		OrganizationID:  organizationID,
		AccessTokenEnc:  row.AccessTokenEnc,
		RefreshTokenEnc: row.RefreshTokenEnc,
		IDTokenEnc:      row.IDTokenEnc,
		CSRFHash:        row.CsrfHash,
		ExpiresAt:       row.ExpiresAt.Time,
		AccessExpiresAt: row.AccessExpiresAt.Time,
	}, nil
}

func (p *PostgresStore) Get(ctx context.Context, sessionHash []byte) (Session, error) {
	if len(sessionHash) != 32 {
		return Session{}, ports.ErrInvalid
	}
	queries := dbgen.New(p.db)
	// Cleanup on read makes an expired cookie unusable even before a periodic
	// maintenance pass, without keeping a process-local expiry cache.
	if e := queries.DeleteExpiredBFFSession(ctx, sessionHash); e != nil {
		return Session{}, e
	}
	row, e := queries.GetBFFSession(ctx, sessionHash)
	if errors.Is(e, pgx.ErrNoRows) {
		return Session{}, ports.ErrNotFound
	}
	if e != nil {
		return Session{}, e
	}
	return sessionFromRow(row)
}

// UpdateLocked locks the session row with SELECT ... FOR UPDATE while the
// caller rotates refresh/access tokens. Concurrent refreshes therefore
// serialize in PostgreSQL rather than consuming the same rotating token twice.
func (p *PostgresStore) UpdateLocked(ctx context.Context, sessionHash []byte, fn func(Session) (Session, error)) (Session, error) {
	if len(sessionHash) != 32 {
		return Session{}, ports.ErrInvalid
	}
	tx, e := p.db.Begin(ctx)
	if e != nil {
		return Session{}, e
	}
	defer tx.Rollback(ctx)
	queries := dbgen.New(tx)
	row, e := queries.GetBFFSessionForUpdate(ctx, sessionHash)
	if errors.Is(e, pgx.ErrNoRows) {
		return Session{}, ports.ErrNotFound
	}
	if e != nil {
		return Session{}, e
	}
	session, e := sessionFromRow(row)
	if e != nil {
		return Session{}, e
	}
	updated, e := fn(session)
	if e != nil {
		return Session{}, e
	}
	if len(updated.AccessTokenEnc) == 0 || updated.AccessExpiresAt.IsZero() {
		return Session{}, ports.ErrInvalid
	}
	if e = queries.UpdateBFFSessionTokens(ctx, dbgen.UpdateBFFSessionTokensParams{
		SessionHash:     sessionHash,
		AccessTokenEnc:  updated.AccessTokenEnc,
		RefreshTokenEnc: updated.RefreshTokenEnc,
		IDTokenEnc:      updated.IDTokenEnc,
		AccessExpiresAt: pgtype.Timestamptz{Time: updated.AccessExpiresAt.UTC(), Valid: true},
	}); e != nil {
		return Session{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Session{}, e
	}
	return updated, nil
}

func (p *PostgresStore) Delete(ctx context.Context, sessionHash []byte) error {
	if len(sessionHash) != 32 {
		return ports.ErrInvalid
	}
	return dbgen.New(p.db).DeleteBFFSession(ctx, sessionHash)
}

// EnsurePersonalOrganization serializes provisioning for one subject across
// API instances. The transaction lock is released on crash; a retry then finds
// the deterministic organization by name and completes the mapping.
func (p *PostgresStore) EnsurePersonalOrganization(ctx context.Context, issuer, subject string, ensure func(context.Context) (string, error)) (string, error) {
	if issuer == "" || subject == "" || ensure == nil {
		return "", ports.ErrInvalid
	}
	tx, e := p.db.Begin(ctx)
	if e != nil {
		return "", e
	}
	defer tx.Rollback(ctx)
	queries := dbgen.New(tx)
	if e = queries.LockBFFPersonalOrganization(ctx, dbgen.LockBFFPersonalOrganizationParams{Column1: nullableText(issuer), Column2: nullableText(subject)}); e != nil {
		return "", e
	}
	if organizationID, e := queries.GetBFFPersonalOrganization(ctx, dbgen.GetBFFPersonalOrganizationParams{Issuer: issuer, Subject: subject}); e == nil {
		if e = tx.Commit(ctx); e != nil {
			return "", e
		}
		return organizationID, nil
	} else if !errors.Is(e, pgx.ErrNoRows) {
		return "", e
	}
	organizationID, e := ensure(ctx)
	if e != nil || organizationID == "" {
		return "", e
	}
	if e = queries.BindBFFPersonalOrganization(ctx, dbgen.BindBFFPersonalOrganizationParams{Issuer: issuer, Subject: subject, OrganizationID: organizationID}); e != nil {
		return "", e
	}
	// Another transaction may have won a race before the advisory lock was
	// acquired; the unique key makes the stored value authoritative.
	stored, e := queries.GetBFFPersonalOrganization(ctx, dbgen.GetBFFPersonalOrganizationParams{Issuer: issuer, Subject: subject})
	if e != nil {
		return "", e
	}
	if e = tx.Commit(ctx); e != nil {
		return "", e
	}
	return stored, nil
}

// PruneExpired is intended for maintenance jobs; Get also removes its own
// expired row on read.
func (p *PostgresStore) PruneExpired(ctx context.Context) error {
	return dbgen.New(p.db).PruneExpiredBFFSessions(ctx)
}
