package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) CreateShare(ctx context.Context, p Principal, spaceID string, in ShareInput) (ShareCreated, error) {
	if err := checkPrincipal(p); err != nil {
		return ShareCreated{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return ShareCreated{}, err
	}
	if err = requireRole(policy, RoleOwner); err != nil {
		return ShareCreated{}, err
	}
	if !validID(in.FileID) || !validID(in.VersionID) {
		return ShareCreated{}, invalidf("file_id and version_id are required")
	}
	if in.TTLSeconds < 1 || in.TTLSeconds > 365*24*3600 {
		return ShareCreated{}, invalidf("ttl_seconds must be between 1 and 31536000")
	}
	var exists bool
	err = s.db.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM acd.files f
		JOIN acd.versions v ON v.space_id=f.space_id AND v.file_id=f.entry_id
		WHERE f.space_id=$1 AND f.entry_id=$2 AND v.id=$3
		AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp()))`,
		spaceID, in.FileID, in.VersionID).Scan(&exists)
	if err != nil {
		return ShareCreated{}, err
	}
	if !exists {
		return ShareCreated{}, ErrNotFound
	}
	for attempt := 0; attempt < 3; attempt++ {
		token := newToken()
		id := newID()
		var (
			created time.Time
			expires time.Time
		)
		err = s.db.QueryRow(ctx, `INSERT INTO acd.shares(id,space_id,file_id,version_id,token_hash,created_by,expires_at)
			VALUES($1,$2,$3,$4,$5,$6,clock_timestamp() + make_interval(secs => $7::double precision))
			RETURNING created_at,expires_at`,
			id, spaceID, in.FileID, in.VersionID, hashToken(token), p.ID, in.TTLSeconds).Scan(&created, &expires)
		if isUniqueViolation(err) {
			continue
		}
		if err != nil {
			return ShareCreated{}, err
		}
		return ShareCreated{
			Share: Share{ID: id, SpaceID: spaceID, FileID: in.FileID, VersionID: in.VersionID,
				CreatedBy: p.ID, CreatedAt: created, ExpiresAt: expires},
			Token: token,
		}, nil
	}
	return ShareCreated{}, temporaryf("could not allocate a share token")
}

func (s *Store) ListShares(ctx context.Context, p Principal, spaceID string) ([]Share, error) {
	if err := checkPrincipal(p); err != nil {
		return nil, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return nil, err
	}
	if err = requireRole(policy, RoleOwner); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT id,space_id,file_id,version_id,created_by,created_at,expires_at,revoked_at
		FROM acd.shares WHERE space_id=$1 ORDER BY created_at DESC,id DESC`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		var item Share
		if err := rows.Scan(&item.ID, &item.SpaceID, &item.FileID, &item.VersionID, &item.CreatedBy,
			&item.CreatedAt, &item.ExpiresAt, &item.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) RevokeShare(ctx context.Context, p Principal, spaceID, shareID string) error {
	if err := checkPrincipal(p); err != nil {
		return err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return err
	}
	if err = requireRole(policy, RoleOwner); err != nil {
		return err
	}
	if !validID(shareID) {
		return invalidf("share_id is invalid")
	}
	result, err := s.db.Exec(ctx, `UPDATE acd.shares SET revoked_at=clock_timestamp()
		WHERE space_id=$1 AND id=$2 AND revoked_at IS NULL`, spaceID, shareID)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ReadShared resolves a public token. Revoked, expired, deleted or nonexistent
// shares are indistinguishable to avoid leaking object existence.
func (s *Store) ReadShared(ctx context.Context, token string) (SharedDownload, error) {
	if token == "" || len(token) > 256 {
		return SharedDownload{}, ErrNotFound
	}
	var (
		out               SharedDownload
		versionID, hash   string
		mediaType, author string
		seq, size         int64
		versionCreated    time.Time
	)
	err := s.db.QueryRow(ctx, `SELECT sh.id,sh.space_id,sh.file_id,sh.version_id,sh.created_by,sh.created_at,
		sh.expires_at,sh.revoked_at,e.name,v.id,v.seq,v.blob_hash,v.size,v.media_type,v.author,v.created_at
		FROM acd.shares sh
		JOIN acd.files f ON f.space_id=sh.space_id AND f.entry_id=sh.file_id
		JOIN acd.entries e ON e.space_id=f.space_id AND e.id=f.entry_id
		JOIN acd.versions v ON v.space_id=sh.space_id AND v.file_id=sh.file_id AND v.id=sh.version_id
		WHERE sh.token_hash=$1 AND sh.revoked_at IS NULL AND sh.expires_at > clock_timestamp()
		AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())`,
		hashToken(token)).
		Scan(&out.Share.ID, &out.Share.SpaceID, &out.Share.FileID, &out.Share.VersionID,
			&out.Share.CreatedBy, &out.Share.CreatedAt, &out.Share.ExpiresAt, &out.Share.RevokedAt,
			&out.Name, &versionID, &seq, &hash, &size, &mediaType, &author, &versionCreated)
	if errors.Is(err, pgx.ErrNoRows) {
		return SharedDownload{}, ErrNotFound
	}
	if err != nil {
		return SharedDownload{}, err
	}
	data, err := s.blobs.Get(ctx, hash)
	if err != nil {
		return SharedDownload{}, temporaryf("shared content is unavailable")
	}
	if int64(len(data)) != size {
		return SharedDownload{}, temporaryf("shared content is incomplete")
	}
	out.Version = Version{ID: versionID, SpaceID: out.Share.SpaceID, FileID: out.Share.FileID,
		Seq: seq, Hash: hash, Size: size, MediaType: mediaType, Author: author, CreatedAt: versionCreated}
	out.Data = data
	return out, nil
}
