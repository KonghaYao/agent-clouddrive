package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Inspect returns administrative counts without mutating state.
func (s *Store) Inspect(ctx context.Context) (InspectReport, error) {
	var out InspectReport
	counts := []struct {
		dest *int
		sql  string
	}{
		{&out.Spaces, `SELECT count(*) FROM acd.spaces`},
		{&out.Folders, `SELECT count(*) FROM acd.entries WHERE kind='folder'`},
		{&out.Files, `SELECT count(*) FROM acd.entries WHERE kind='file'`},
		{&out.LiveFiles, `SELECT count(*) FROM acd.files WHERE deleted_at IS NULL AND (expires_at IS NULL OR expires_at > clock_timestamp())`},
		{&out.Versions, `SELECT count(*) FROM acd.versions`},
		{&out.Shares, `SELECT count(*) FROM acd.shares`},
		{&out.Requests, `SELECT count(*) FROM acd.requests`},
	}
	for _, c := range counts {
		if err := s.db.QueryRow(ctx, c.sql).Scan(c.dest); err != nil {
			return out, err
		}
	}
	if err := s.db.QueryRow(ctx, `SELECT count(*),coalesce(sum(size),0) FROM acd.blobs`).
		Scan(&out.Blobs, &out.TotalSize); err != nil {
		return out, err
	}
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM acd.blobs b
		WHERE NOT EXISTS (SELECT 1 FROM acd.versions v WHERE v.blob_hash=b.hash)`).Scan(&out.Orphans); err != nil {
		return out, err
	}
	return out, nil
}

// Verify checks every referenced object's bytes and basic ownership invariants.
// full=false checks current heads; full=true checks every historical version.
func (s *Store) Verify(ctx context.Context, spaceID string, full bool) (VerifyReport, error) {
	out := VerifyReport{}
	args := []any{}
	filter := ""
	if spaceID != "" {
		if !validID(spaceID) {
			return out, invalidf("space_id is invalid")
		}
		filter = " WHERE v.space_id=$1"
		args = append(args, spaceID)
	}
	query := `SELECT v.id,v.space_id,v.file_id,v.blob_hash,v.size FROM acd.versions v`
	if !full {
		query += ` JOIN acd.files f ON f.space_id=v.space_id AND f.entry_id=v.file_id AND f.head_version_id=v.id`
	}
	query += filter
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, space, file, hash string
		var size int64
		if err := rows.Scan(&id, &space, &file, &hash, &size); err != nil {
			return out, err
		}
		out.Checked++
		data, err := s.blobs.Get(ctx, hash)
		if err != nil {
			out.Failed++
			out.Errors = append(out.Errors, fmt.Sprintf("version %s/%s: content missing", space, id))
			continue
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != size || hex.EncodeToString(sum[:]) != hash {
			out.Failed++
			out.Errors = append(out.Errors, fmt.Sprintf("version %s/%s: hash or size mismatch", space, id))
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	var unowned int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM acd.spaces s WHERE NOT EXISTS
		(SELECT 1 FROM acd.grants g WHERE g.space_id=s.id AND g.role='owner')`).Scan(&unowned); err != nil {
		return out, err
	}
	if unowned > 0 {
		out.Failed++
		out.Errors = append(out.Errors, fmt.Sprintf("%d spaces have no owner", unowned))
	}
	var badShares int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM acd.shares sh
		WHERE NOT EXISTS (SELECT 1 FROM acd.versions v
		WHERE v.space_id=sh.space_id AND v.file_id=sh.file_id AND v.id=sh.version_id)`).Scan(&badShares); err != nil {
		return out, err
	}
	if badShares > 0 {
		out.Failed++
		out.Errors = append(out.Errors, fmt.Sprintf("%d shares reference missing versions", badShares))
	}
	return out, nil
}
