package core

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func lockTree(ctx context.Context, tx pgx.Tx, spaceID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:tree:"+spaceID)
	return err
}

func (s *Store) CreateFolder(ctx context.Context, p Principal, spaceID string, in FolderInput) (Entry, error) {
	if err := checkPrincipal(p); err != nil {
		return Entry{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Entry{}, err
	}
	defer tx.Rollback(context.Background())
	policy, err := s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return Entry{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return Entry{}, err
	}
	if policy.Mode != "free" {
		return Entry{}, forbiddenf("fixed spaces do not allow folder creation")
	}
	path, err := NormalizePath(in.Path)
	if err != nil {
		return Entry{}, err
	}
	if path == "/" {
		return Entry{}, invalidf("the root folder already exists")
	}
	if err = lockTree(ctx, tx, spaceID); err != nil {
		return Entry{}, err
	}
	parentPath := ParentPath(path)
	var parentID string
	err = tx.QueryRow(ctx, `SELECT id FROM acd.entries
		WHERE space_id=$1 AND path=$2 AND kind='folder'`, spaceID, parentPath).Scan(&parentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotFound
	}
	if err != nil {
		return Entry{}, err
	}
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries WHERE space_id=$1 AND path=$2)`,
		spaceID, path).Scan(&exists); err != nil {
		return Entry{}, err
	}
	if exists {
		return Entry{}, conflictf(ErrPathConflict, "path already exists")
	}
	id := newID()
	var createdAt time.Time
	err = tx.QueryRow(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision)
		VALUES($1,$2,$3,'folder',$4,$5,1) RETURNING created_at`,
		id, spaceID, parentID, BaseName(path), path).Scan(&createdAt)
	if isUniqueViolation(err) {
		return Entry{}, conflictf(ErrPathConflict, "path already exists")
	}
	if err != nil {
		return Entry{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Entry{}, err
	}
	return Entry{ID: id, SpaceID: spaceID, ParentID: parentID, Kind: "folder",
		Name: BaseName(path), Path: path, Revision: 1, CreatedAt: createdAt}, nil
}

func (s *Store) MoveFolder(ctx context.Context, p Principal, spaceID, folderID string, in FolderPatch) (Entry, error) {
	if err := checkPrincipal(p); err != nil {
		return Entry{}, err
	}
	if !validID(folderID) || in.Revision <= 0 {
		return Entry{}, invalidf("folder_id and revision are required")
	}
	target, err := NormalizePath(in.Path)
	if err != nil {
		return Entry{}, err
	}
	if target == "/" {
		return Entry{}, invalidf("the root folder cannot be moved")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Entry{}, err
	}
	defer tx.Rollback(context.Background())
	policy, err := s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return Entry{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return Entry{}, err
	}
	if policy.Mode != "free" {
		return Entry{}, forbiddenf("fixed spaces do not allow folder moves")
	}
	if err = lockTree(ctx, tx, spaceID); err != nil {
		return Entry{}, err
	}
	var (
		oldPath   string
		revision  int64
		createdAt time.Time
	)
	err = tx.QueryRow(ctx, `SELECT path,revision,created_at FROM acd.entries
		WHERE space_id=$1 AND id=$2 AND kind='folder' FOR UPDATE`, spaceID, folderID).
		Scan(&oldPath, &revision, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotFound
	}
	if err != nil {
		return Entry{}, err
	}
	if revision != in.Revision {
		return Entry{}, conflictf(ErrVersionConflict, "folder revision changed")
	}
	if oldPath == "/" {
		return Entry{}, invalidf("the root folder cannot be moved")
	}
	if target == oldPath {
		return Entry{ID: folderID, SpaceID: spaceID, Kind: "folder", Name: BaseName(oldPath),
			Path: oldPath, Revision: revision, CreatedAt: createdAt}, nil
	}
	if strings.HasPrefix(target, oldPath+"/") {
		return Entry{}, conflictf(ErrPathConflict, "cannot move a folder into its own subtree")
	}
	parentPath := ParentPath(target)
	var parentID string
	err = tx.QueryRow(ctx, `SELECT id FROM acd.entries
		WHERE space_id=$1 AND path=$2 AND kind='folder'`, spaceID, parentPath).Scan(&parentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotFound
	}
	if err != nil {
		return Entry{}, err
	}
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries WHERE space_id=$1 AND path=$2)`,
		spaceID, target).Scan(&exists); err != nil {
		return Entry{}, err
	}
	if exists {
		return Entry{}, conflictf(ErrPathConflict, "target path already exists")
	}
	if _, err = tx.Exec(ctx, `SET CONSTRAINTS acd.entries_path_uq, acd.entries_name_uq DEFERRED`); err != nil {
		return Entry{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE acd.entries SET path=$3,name=$4,revision=revision+1
		WHERE space_id=$1 AND id=$2 AND revision=$5 AND kind='folder'`,
		spaceID, folderID, target, BaseName(target), in.Revision)
	if isUniqueViolation(err) {
		return Entry{}, conflictf(ErrPathConflict, "target path already exists")
	}
	if err != nil {
		return Entry{}, err
	}
	if result.RowsAffected() == 0 {
		return Entry{}, conflictf(ErrVersionConflict, "folder revision changed")
	}
	_, err = tx.Exec(ctx, `UPDATE acd.entries
		SET path=$3 || substring(path from char_length($2)+1), revision=revision+1
		WHERE space_id=$1 AND path LIKE $2 || '/%'`, spaceID, oldPath, target)
	if isUniqueViolation(err) {
		return Entry{}, conflictf(ErrPathConflict, "target subtree conflicts")
	}
	if err != nil {
		return Entry{}, err
	}
	_, err = tx.Exec(ctx, `UPDATE acd.search_docs
		SET path=$3 || substring(path from char_length($2)+1), updated_at=clock_timestamp()
		WHERE space_id=$1 AND (path=$2 OR path LIKE $2 || '/%')`, spaceID, oldPath, target)
	if err != nil {
		return Entry{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Entry{}, err
	}
	return Entry{ID: folderID, SpaceID: spaceID, ParentID: parentID, Kind: "folder",
		Name: BaseName(target), Path: target, Revision: revision + 1, CreatedAt: createdAt}, nil
}

func (s *Store) DeleteFolder(ctx context.Context, p Principal, spaceID, folderID string, revision int64) error {
	if err := checkPrincipal(p); err != nil {
		return err
	}
	if !validID(folderID) || revision <= 0 {
		return invalidf("folder_id and revision are required")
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
	if policy.Mode != "free" {
		return forbiddenf("fixed spaces do not allow folder deletion")
	}
	if err = lockTree(ctx, tx, spaceID); err != nil {
		return err
	}
	var path string
	var current int64
	err = tx.QueryRow(ctx, `SELECT path,revision FROM acd.entries
		WHERE space_id=$1 AND id=$2 AND kind='folder' FOR UPDATE`, spaceID, folderID).Scan(&path, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if path == "/" {
		return forbiddenf("the root folder cannot be deleted")
	}
	if current != revision {
		return conflictf(ErrVersionConflict, "folder revision changed")
	}
	var children bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries WHERE space_id=$1 AND parent_id=$2)`,
		spaceID, folderID).Scan(&children); err != nil {
		return err
	}
	if children {
		return conflictf(ErrPathConflict, "folder is not empty")
	}
	result, err := tx.Exec(ctx, `DELETE FROM acd.entries WHERE space_id=$1 AND id=$2 AND revision=$3 AND kind='folder'`,
		spaceID, folderID, revision)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return conflictf(ErrVersionConflict, "folder revision changed")
	}
	return tx.Commit(ctx)
}
