package core

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core/index"
	"github.com/jackc/pgx/v5"
)

func (s *Store) PatchFile(ctx context.Context, p Principal, spaceID, fileID string, in FilePatch) (File, error) {
	if err := checkPrincipal(p); err != nil {
		return File{}, err
	}
	if !validID(fileID) || in.Revision <= 0 {
		return File{}, invalidf("file_id and revision are required")
	}
	if in.Path == nil && in.Metadata == nil && in.ExpiresAt == nil && !in.ClearExpiry {
		return File{}, invalidf("at least one file property is required")
	}
	if in.ExpiresAt != nil && in.ClearExpiry {
		return File{}, invalidf("expires_at and clear_expiry are mutually exclusive")
	}
	var targetPath string
	if in.Path != nil {
		var err error
		targetPath, err = NormalizePath(*in.Path)
		if err != nil {
			return File{}, err
		}
		if targetPath == "/" {
			return File{}, invalidf("a file cannot replace the root folder")
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return File{}, err
	}
	defer tx.Rollback(context.Background())
	policy, err := s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return File{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return File{}, err
	}
	if in.Path != nil {
		if err = lockTree(ctx, tx, spaceID); err != nil {
			return File{}, err
		}
	}
	var (
		oldPath, oldName, oldParentID string
		revision                      int64
		expires                       *time.Time
		deleted                       *time.Time
		contentType                   string
		metadataRaw                   []byte
		headVersion                   string
		docBody                       *string
		docIndexed                    *bool
		wasLive                       bool
	)
	err = tx.QueryRow(ctx, `SELECT e.path,e.name,coalesce(e.parent_id,''),e.revision,f.expires_at,f.deleted_at,f.content_type,
		f.metadata::text,f.head_version_id,sd.body,sd.indexed,
		(f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())) AS live
		FROM acd.entries e JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
		LEFT JOIN acd.search_docs sd ON sd.space_id=f.space_id AND sd.file_id=f.entry_id
		WHERE e.space_id=$1 AND e.id=$2 AND e.kind='file' FOR UPDATE OF e,f`, spaceID, fileID).
		Scan(&oldPath, &oldName, &oldParentID, &revision, &expires, &deleted, &contentType,
			&metadataRaw, &headVersion, &docBody, &docIndexed, &wasLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, err
	}
	if deleted != nil {
		return File{}, ErrNotFound
	}
	if revision != in.Revision {
		return File{}, conflictf(ErrVersionConflict, "file revision changed")
	}
	restoring := in.ClearExpiry || in.ExpiresAt != nil && in.ExpiresAt.After(time.Now())
	if !wasLive && !restoring {
		return File{}, ErrNotFound
	}
	if in.ExpiresAt != nil && !in.ExpiresAt.After(time.Now()) {
		return File{}, invalidf("expires_at must be in the future")
	}

	newPath, newName := oldPath, oldName
	newParentID := oldParentID
	moved := false
	if in.Path != nil && targetPath != oldPath {
		parentPath := ParentPath(targetPath)
		var parentID string
		err = tx.QueryRow(ctx, `SELECT id FROM acd.entries
			WHERE space_id=$1 AND path=$2 AND kind='folder'`, spaceID, parentPath).Scan(&parentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return File{}, ErrNotFound
		}
		if err != nil {
			return File{}, err
		}
		if policy.Mode == "fixed" {
			allowed, err := s.fixedFolderAllowed(ctx, tx, spaceID, parentPath)
			if err != nil {
				return File{}, err
			}
			if !allowed {
				return File{}, forbiddenf("target folder is outside the fixed template")
			}
		}
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries WHERE space_id=$1 AND path=$2)`,
			spaceID, targetPath).Scan(&exists); err != nil {
			return File{}, err
		}
		if exists {
			return File{}, conflictf(ErrPathConflict, "target path already exists")
		}
		newPath, newName, moved = targetPath, BaseName(targetPath), true
		newParentID = parentID
	}

	newMetadataRaw := metadataRaw
	newMetadata := map[string]any(nil)
	if in.Metadata != nil {
		newMetadata, newMetadataRaw, err = CanonicalMetadataRaw(in.Metadata)
		if err != nil {
			return File{}, err
		}
	} else if err = json.Unmarshal(metadataRaw, &newMetadata); err != nil {
		return File{}, err
	}
	if newMetadata == nil {
		newMetadata = map[string]any{}
	}

	newExpires := expires
	if in.ClearExpiry {
		newExpires = nil
	}
	if in.ExpiresAt != nil {
		value := *in.ExpiresAt
		newExpires = &value
	}

	newContentType := contentType
	newBody := ""
	if docBody != nil {
		newBody = *docBody
	}
	newIndexed := docIndexed != nil && *docIndexed
	if moved {
		newContentType = index.MediaType(newName)
		switch {
		case !index.Textual(newName):
			newBody, newIndexed = "", false
		case !newIndexed:
			data, err := s.blobs.Get(ctx, headVersion)
			if err != nil {
				return File{}, temporaryf("file content is unavailable")
			}
			newBody, newIndexed, _ = index.Extract(newName, data)
		}
	} else if docIndexed == nil {
		data, err := s.blobs.Get(ctx, headVersion)
		if err != nil {
			return File{}, temporaryf("file content is unavailable")
		}
		newBody, newIndexed, _ = index.Extract(newName, data)
	}

	result, err := tx.Exec(ctx, `UPDATE acd.entries SET path=$3,name=$4,parent_id=$6,revision=revision+1
		WHERE space_id=$1 AND id=$2 AND revision=$5 AND kind='file'`,
		spaceID, fileID, newPath, newName, in.Revision, newParentID)
	if isUniqueViolation(err) {
		return File{}, conflictf(ErrPathConflict, "target path already exists")
	}
	if err != nil {
		return File{}, err
	}
	if result.RowsAffected() == 0 {
		return File{}, conflictf(ErrVersionConflict, "file revision changed")
	}
	if _, err = tx.Exec(ctx, `UPDATE acd.files SET metadata=$2::jsonb,expires_at=$3,content_type=$4,
		updated_at=clock_timestamp() WHERE space_id=$1 AND entry_id=$5`,
		spaceID, string(newMetadataRaw), newExpires, newContentType, fileID); err != nil {
		return File{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO acd.search_docs(space_id,file_id,version_id,name,path,body,indexed,media_type,metadata,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,clock_timestamp())
		ON CONFLICT(space_id,file_id) DO UPDATE SET version_id=EXCLUDED.version_id,name=EXCLUDED.name,
		path=EXCLUDED.path,body=EXCLUDED.body,indexed=EXCLUDED.indexed,media_type=EXCLUDED.media_type,
		metadata=EXCLUDED.metadata,updated_at=clock_timestamp()`,
		spaceID, fileID, headVersion, newName, newPath, newBody, newIndexed, newContentType, string(newMetadataRaw)); err != nil {
		return File{}, err
	}
	var liveAfter bool
	if err = tx.QueryRow(ctx, `SELECT (deleted_at IS NULL AND (expires_at IS NULL OR expires_at > clock_timestamp()))
		FROM acd.files WHERE space_id=$1 AND entry_id=$2`, spaceID, fileID).Scan(&liveAfter); err != nil {
		return File{}, err
	}
	if wasLive != liveAfter {
		if err = revokeFileShares(ctx, tx, spaceID, fileID); err != nil {
			return File{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return File{}, err
	}
	return s.GetFile(ctx, p, spaceID, fileID)
}

func (s *Store) DeleteFile(ctx context.Context, p Principal, spaceID, fileID string, revision int64) error {
	if err := checkPrincipal(p); err != nil {
		return err
	}
	if !validID(fileID) || revision <= 0 {
		return invalidf("file_id and revision are required")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	policy, err := s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return err
	}
	var current int64
	var deleted *time.Time
	err = tx.QueryRow(ctx, `SELECT e.revision,f.deleted_at FROM acd.entries e
		JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
		WHERE e.space_id=$1 AND e.id=$2 AND e.kind='file' FOR UPDATE OF e,f`, spaceID, fileID).
		Scan(&current, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if deleted != nil {
		return ErrNotFound
	}
	if current != revision {
		return conflictf(ErrVersionConflict, "file revision changed")
	}
	result, err := tx.Exec(ctx, `UPDATE acd.entries SET revision=revision+1
		WHERE space_id=$1 AND id=$2 AND revision=$3 AND kind='file'`, spaceID, fileID, revision)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return conflictf(ErrVersionConflict, "file revision changed")
	}
	if _, err = tx.Exec(ctx, `UPDATE acd.files SET deleted_at=clock_timestamp(),updated_at=clock_timestamp()
		WHERE space_id=$1 AND entry_id=$2`, spaceID, fileID); err != nil {
		return err
	}
	if err = revokeFileShares(ctx, tx, spaceID, fileID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func revokeFileShares(ctx context.Context, q dbtx, spaceID, fileID string) error {
	_, err := q.Exec(ctx, `UPDATE acd.shares SET revoked_at=clock_timestamp()
		WHERE space_id=$1 AND file_id=$2 AND revoked_at IS NULL`, spaceID, fileID)
	return err
}
