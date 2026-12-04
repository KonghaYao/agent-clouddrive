// Package version advances a file head and inserts an immutable revision in
// the caller's PostgreSQL transaction. The caller owns access checks, template
// rules, blob persistence and request replay.
package version

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrConflict means the path already exists on create, or its current version
// did not match the caller's base on update.
var ErrConflict = errors.New("file head changed")

// Change describes an authorized write to a canonical path. Leave BaseVersion
// empty to create a file. Hash must reference an already durable blob.
type Change struct {
	Space, Path, BaseVersion string
	Hash, Author, ArtifactID string
	Body                     string
	RequestID, Fingerprint   string
}

type Revision struct {
	ID, FileID string
	Created    time.Time
}

// Append reserves the head with a conditional write. The deferred foreign key
// requires that the new version belong to the same file at commit. Roll back
// the transaction on error. The returned revision is visible after commit.
func Append(ctx context.Context, tx pgx.Tx, c Change) (Revision, error) {
	var v Revision
	var err error
	if c.BaseVersion == "" {
		err = tx.QueryRow(ctx, `INSERT INTO acd_library.files(space,id,path,head)
 VALUES($1,replace(gen_random_uuid()::text,'-',''),$2,replace(gen_random_uuid()::text,'-',''))
 ON CONFLICT(space,path) DO NOTHING RETURNING id,head`, c.Space, c.Path).Scan(&v.FileID, &v.ID)
	} else {
		err = tx.QueryRow(ctx, `UPDATE acd_library.files SET head=replace(gen_random_uuid()::text,'-','')
 WHERE space=$1 AND path=$2 AND head=$3 RETURNING id,head`, c.Space, c.Path, c.BaseVersion).Scan(&v.FileID, &v.ID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Revision{}, ErrConflict
	}
	if err != nil {
		return Revision{}, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO acd_library.versions(space,id,file_id,hash,author,artifact_id,body,request_id,fingerprint)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING created`, c.Space, v.ID, v.FileID, c.Hash, c.Author, c.ArtifactID, c.Body, c.RequestID, c.Fingerprint).Scan(&v.Created)
	if err != nil {
		return Revision{}, err
	}
	return v, nil
}
