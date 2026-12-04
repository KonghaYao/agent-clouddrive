package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/agentclouddrive/agent-clouddrive/core/index"
	"github.com/jackc/pgx/v5"
)

// Reindex rebuilds the derived search documents from current heads. A version
// change that commits during the rebuild wins: the conditional update refuses to
// overwrite a newer head with bytes read before it.
func (s *Store) Reindex(ctx context.Context, spaceID string) (ReindexReport, error) {
	report := ReindexReport{}
	if spaceID != "" && !validID(spaceID) {
		return report, invalidf("space_id is invalid")
	}
	args := []any{}
	filter := ""
	if spaceID != "" {
		filter = " AND f.space_id=$1"
		args = append(args, spaceID)
	}
	rows, err := s.db.Query(ctx, `SELECT f.space_id,f.entry_id,e.name,e.path,f.head_version_id,
		f.metadata::text,v.blob_hash,v.size
		FROM acd.files f
		JOIN acd.entries e ON e.space_id=f.space_id AND e.id=f.entry_id
		JOIN acd.versions v ON v.space_id=f.space_id AND v.file_id=f.entry_id AND v.id=f.head_version_id
		WHERE f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())`+filter+
		` ORDER BY f.space_id,f.entry_id`, args...)
	if err != nil {
		return report, err
	}
	type target struct {
		spaceID, fileID, name, path, versionID, hash string
		size                                         int64
		metadata                                     []byte
	}
	targets := []target{}
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.spaceID, &t.fileID, &t.name, &t.path, &t.versionID, &t.metadata, &t.hash, &t.size); err != nil {
			rows.Close()
			return report, err
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return report, err
	}
	rows.Close()
	report.Scanned = len(targets)
	for _, t := range targets {
		data, err := s.blobs.Get(ctx, t.hash)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s/%s: content unavailable", t.spaceID, t.fileID))
			report.Skipped++
			continue
		}
		if int64(len(data)) != t.size {
			report.Errors = append(report.Errors, fmt.Sprintf("%s/%s: content size mismatch", t.spaceID, t.fileID))
			report.Skipped++
			continue
		}
		body, indexed, mediaType := index.Extract(t.name, data)
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return report, err
		}
		var current string
		err = tx.QueryRow(ctx, `SELECT head_version_id FROM acd.files
			WHERE space_id=$1 AND entry_id=$2 FOR UPDATE`, t.spaceID, t.fileID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && current != t.versionID {
			tx.Rollback(ctx)
			report.Skipped++
			continue
		}
		if err != nil {
			tx.Rollback(ctx)
			return report, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO acd.search_docs(space_id,file_id,version_id,name,path,body,indexed,media_type,metadata,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,clock_timestamp())
			ON CONFLICT(space_id,file_id) DO UPDATE SET version_id=EXCLUDED.version_id,name=EXCLUDED.name,
			path=EXCLUDED.path,body=EXCLUDED.body,indexed=EXCLUDED.indexed,media_type=EXCLUDED.media_type,
			metadata=EXCLUDED.metadata,updated_at=clock_timestamp()`,
			t.spaceID, t.fileID, t.versionID, t.name, t.path, body, indexed, mediaType, string(t.metadata))
		if err != nil {
			tx.Rollback(ctx)
			return report, err
		}
		if err = tx.Commit(ctx); err != nil {
			return report, err
		}
		report.Updated++
	}
	removeArgs := []any{}
	removeFilter := ""
	if spaceID != "" {
		removeFilter = " AND sd.space_id=$1"
		removeArgs = append(removeArgs, spaceID)
	}
	result, err := s.db.Exec(ctx, `DELETE FROM acd.search_docs sd
		WHERE NOT EXISTS (SELECT 1 FROM acd.files f
		WHERE f.space_id=sd.space_id AND f.entry_id=sd.file_id)`+removeFilter, removeArgs...)
	if err != nil {
		return report, err
	}
	report.Removed = int(result.RowsAffected())
	return report, nil
}
