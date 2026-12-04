package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"slices"
	"strings"
	"unicode/utf8"

	"github.com/agentclouddrive/agent-clouddrive/core/index"
	"github.com/agentclouddrive/agent-clouddrive/core/template"
	"github.com/agentclouddrive/agent-clouddrive/core/version"
	"github.com/jackc/pgx/v5"
)

// A template is immutable once installed. Replaying initialization with the
// same canonical set (even in another order) is safe.
func (s *Store) InitLibrary(ctx context.Context, a Actor, paths []string) error {
	if err := checkActor(a, true); err != nil {
		return err
	}
	folders, err := template.Folders(paths)
	if err != nil {
		return ErrInvalid
	}
	_, err = s.db.Exec(ctx, `INSERT INTO acd_library.libraries(space,folders) VALUES ($1,$2)
 ON CONFLICT (space) DO NOTHING`, a.Space, folders)
	if err != nil {
		return err
	}
	actual, err := s.folders(ctx, a.Space)
	if err != nil {
		return err
	}
	if !slices.Equal(actual, folders) {
		return ErrConflict
	}
	return nil
}

func (s *Store) folders(ctx context.Context, space string) ([]string, error) {
	var folders []string
	err := s.db.QueryRow(ctx, `SELECT folders FROM acd_library.libraries WHERE space=$1`, space).Scan(&folders)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return folders, err
}

const versionColumns = `v.id,v.file_id,f.path,v.hash,v.author,v.artifact_id,v.created`
const versionJoin = ` FROM acd_library.versions v JOIN acd_library.files f
 ON f.space=v.space AND f.id=v.file_id `

func scanVersion(row pgx.Row) (Version, error) {
	var v Version
	err := row.Scan(&v.ID, &v.FileID, &v.Path, &v.Hash, &v.Author, &v.ArtifactID, &v.Created)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}

func (s *Store) Tree(ctx context.Context, a Actor) (Tree, error) {
	if err := checkActor(a, false); err != nil {
		return Tree{}, err
	}
	folders, err := s.folders(ctx, a.Space)
	if err != nil {
		return Tree{}, err
	}
	rows, err := s.db.Query(ctx, `SELECT `+versionColumns+versionJoin+` WHERE v.space=$1 AND v.id=f.head ORDER BY f.path`, a.Space)
	if err != nil {
		return Tree{}, err
	}
	files, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Version, error) { return scanVersion(r) })
	return Tree{Folders: folders, Files: files}, err
}

func (s *Store) History(ctx context.Context, a Actor, fileID string) ([]Version, error) {
	if err := checkActor(a, false); err != nil {
		return nil, err
	}
	if !validLibraryID(fileID) {
		return nil, ErrInvalid
	}
	rows, err := s.db.Query(ctx, `SELECT `+versionColumns+versionJoin+` WHERE v.space=$1 AND v.file_id=$2 ORDER BY v.created DESC,v.id DESC`, a.Space, fileID)
	if err != nil {
		return nil, err
	}
	result, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Version, error) { return scanVersion(r) })
	if err == nil && len(result) == 0 {
		return nil, ErrNotFound
	}
	return result, err
}

func (s *Store) ReadVersion(ctx context.Context, a Actor, versionID string) (Version, []byte, error) {
	if err := checkActor(a, false); err != nil {
		return Version{}, nil, err
	}
	if !validLibraryID(versionID) {
		return Version{}, nil, ErrInvalid
	}
	v, err := scanVersion(s.db.QueryRow(ctx, `SELECT `+versionColumns+versionJoin+` WHERE v.space=$1 AND v.id=$2`, a.Space, versionID))
	if err != nil {
		return Version{}, nil, err
	}
	data, err := s.blobs.Get(ctx, v.Hash)
	return v, data, err
}

type rowReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// A successful archive can be replayed even after its source artifact expires.
func previousWrite(ctx context.Context, q rowReader, a Actor, key, fp string) (Version, error) {
	var stored, id string
	err := q.QueryRow(ctx, `SELECT fingerprint,id FROM acd_library.versions
 WHERE space=$1 AND author=$2 AND request_id=$3`, a.Space, a.ID, key).Scan(&stored, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, nil
	}
	if err != nil {
		return Version{}, err
	}
	if fp != stored {
		return Version{}, ErrConflict
	}
	return scanVersion(q.QueryRow(ctx, `SELECT `+versionColumns+versionJoin+` WHERE v.space=$1 AND v.id=$2`, a.Space, id))
}

func validLibraryID(id string) bool {
	return len(id) <= 128 && strings.TrimSpace(id) != "" && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

// Write publishes one immutable version. Direct uploads and archived artifacts
// use the same compare-and-swap operation, preserving the task's original ref.
func (s *Store) Write(ctx context.Context, a Actor, in WriteInput) (Version, error) {
	if err := checkActor(a, true); err != nil {
		return Version{}, err
	}
	p, err := template.Path(in.Path)
	if err != nil || p == "/" || len(in.Data) > MaxBytes || !validLibraryID(in.RequestID) ||
		(in.BaseVersion != "" && !validLibraryID(in.BaseVersion)) || (in.ArtifactID != "" && !validLibraryID(in.ArtifactID)) ||
		(in.Data == nil) == (in.ArtifactID == "") {
		return Version{}, ErrInvalid
	}
	folders, err := s.folders(ctx, a.Space)
	if err != nil {
		return Version{}, err
	}
	if !template.Allows(folders, p) {
		return Version{}, ErrInvalid
	}

	key, _ := json.Marshal([]string{p, in.BaseVersion, in.ArtifactID, fmt.Sprintf("%x", sha256.Sum256(in.Data))})
	fp := fmt.Sprintf("%x", sha256.Sum256(key))
	if v, err := previousWrite(ctx, s.db, a, in.RequestID, fp); err != nil || v.ID != "" {
		return v, err
	}

	// Finish blob I/O before taking any database locks. An abandoned upload can
	// leave unreferenced bytes, but it cannot expose a partially written version.
	data := in.Data
	var hash string
	if in.ArtifactID != "" {
		var artifact Artifact
		artifact, data, err = s.ReadArtifact(ctx, a, in.ArtifactID)
		hash = artifact.Hash
	} else {
		hash, err = s.blobs.Put(ctx, data)
	}
	if err != nil {
		return Version{}, err
	}
	body := index.Text(p, data)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Version{}, err
	}
	defer tx.Rollback(context.Background())
	// Serialize retries of the same key, including concurrent calls that target
	// different paths. Conditional writes below serialize competing file edits.
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, a.Space+"/"+a.ID+"/"+in.RequestID)
	if err != nil {
		return Version{}, err
	}
	if v, err := previousWrite(ctx, tx, a, in.RequestID, fp); err != nil || v.ID != "" {
		return v, err
	}
	if in.ArtifactID != "" {
		var live bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd_library.artifacts
 WHERE space=$1 AND id=$2 AND hash=$3 AND (expires IS NULL OR expires>clock_timestamp()))`, a.Space, in.ArtifactID, hash).Scan(&live)
		if err != nil {
			return Version{}, err
		}
		if !live {
			return Version{}, ErrNotFound
		}
	}
	revision, err := version.Append(ctx, tx, version.Change{
		Space: a.Space, Path: p, BaseVersion: in.BaseVersion,
		Hash: hash, Author: a.ID, ArtifactID: in.ArtifactID, Body: body,
		RequestID: in.RequestID, Fingerprint: fp,
	})
	if errors.Is(err, version.ErrConflict) {
		return Version{}, ErrConflict
	}
	if err != nil {
		return Version{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Version{}, err
	}
	return Version{
		ID: revision.ID, FileID: revision.FileID, Created: revision.Created,
		Path: p, Hash: hash, Author: a.ID, ArtifactID: in.ArtifactID,
	}, nil
}
