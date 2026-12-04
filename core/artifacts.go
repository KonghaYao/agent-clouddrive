package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Artifact names are single filename components. Reject control characters
// because names may also appear in download headers.
func validArtifactName(name string) bool {
	return len(name) <= 255 && utf8.ValidString(name) && strings.TrimSpace(name) != "" &&
		name != "." && name != ".." && !strings.ContainsAny(name, "/\\") &&
		strings.IndexFunc(name, unicode.IsControl) == -1
}

func shareDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

const maxTTLSeconds = 365 * 24 * 60 * 60
const artifactColumns = "id,name,hash,author,session_id,task_id,created,expires"

func validFilter(v string) bool {
	return len(v) <= 512 && utf8.ValidString(v) && strings.IndexFunc(v, unicode.IsControl) == -1
}

func scanArtifact(row pgx.Row) (Artifact, error) {
	var a Artifact
	err := row.Scan(&a.ID, &a.Name, &a.Hash, &a.Author, &a.Session, &a.Task, &a.Created, &a.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Artifact{}, ErrNotFound
	}
	return a, err
}

// CreateArtifact preserves the original bytes. Zero TTL means no automatic
// expiry. Expiry limits access without deleting bytes referenced by versions.
func (s *Store) CreateArtifact(ctx context.Context, a Actor, in ArtifactInput) (Artifact, error) {
	if err := checkActor(a, true); err != nil {
		return Artifact{}, err
	}
	if len(in.Data) > MaxBytes || !validArtifactName(in.Name) || !validFilter(in.Session) || !validFilter(in.Task) || in.TTLSeconds < 0 || in.TTLSeconds > maxTTLSeconds {
		return Artifact{}, ErrInvalid
	}
	hash, err := s.blobs.Put(ctx, in.Data)
	if err != nil {
		return Artifact{}, err
	}
	return scanArtifact(s.db.QueryRow(ctx, `INSERT INTO acd_library.artifacts
     (space,id,name,hash,author,session_id,task_id,expires)
     VALUES ($1,$2,$3,$4,$5,$6,$7,now()+make_interval(secs=>NULLIF($8::bigint,0)))
     RETURNING `+artifactColumns, a.Space, newID(), in.Name, hash, a.ID, in.Session, in.Task, in.TTLSeconds))
}

func (s *Store) ListArtifacts(ctx context.Context, a Actor, session, task string) ([]Artifact, error) {
	if err := checkActor(a, false); err != nil {
		return nil, err
	}
	if !validFilter(session) || !validFilter(task) {
		return nil, ErrInvalid
	}
	rows, err := s.db.Query(ctx, `SELECT `+artifactColumns+` FROM acd_library.artifacts
     WHERE space=$1 AND (expires IS NULL OR expires>now())
       AND ($2='' OR session_id=$2) AND ($3='' OR task_id=$3)
     ORDER BY created DESC,id DESC`, a.Space, session, task)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Artifact{}
	for rows.Next() {
		item, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) readArtifactRow(ctx context.Context, row pgx.Row) (Artifact, []byte, error) {
	item, err := scanArtifact(row)
	if err != nil {
		return Artifact{}, nil, err
	}
	data, err := s.blobs.Get(ctx, item.Hash)
	if err != nil {
		return Artifact{}, nil, err
	}
	return item, data, nil
}

func (s *Store) ReadArtifact(ctx context.Context, a Actor, id string) (Artifact, []byte, error) {
	if err := checkActor(a, false); err != nil {
		return Artifact{}, nil, err
	}
	return s.readArtifactRow(ctx, s.db.QueryRow(ctx, `SELECT `+artifactColumns+` FROM acd_library.artifacts
     WHERE space=$1 AND id=$2 AND (expires IS NULL OR expires>now())`, a.Space, id))
}

// CreateShare returns the bearer token once. Only its digest is persisted.
func (s *Store) CreateShare(ctx context.Context, a Actor, id string, ttlSeconds int64) (Share, error) {
	if err := checkActor(a, true); err != nil {
		return Share{}, err
	}
	if ttlSeconds <= 0 || ttlSeconds > maxTTLSeconds {
		return Share{}, ErrInvalid
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return Share{}, err
	}
	share := Share{Token: base64.RawURLEncoding.EncodeToString(secret[:])}
	err := s.db.QueryRow(ctx, `INSERT INTO acd_library.shares(token_hash,space,artifact_id,expires)
     SELECT $1,space,id,least(expires,now()+make_interval(secs=>$4::bigint))
     FROM acd_library.artifacts WHERE space=$2 AND id=$3 AND (expires IS NULL OR expires>now())
     RETURNING expires`, shareDigest(share.Token), a.Space, id, ttlSeconds).Scan(&share.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Share{}, ErrNotFound
	}
	if err != nil {
		return Share{}, err
	}
	return share, nil
}

func (s *Store) RevokeShare(ctx context.Context, a Actor, token string) error {
	if err := checkActor(a, true); err != nil {
		return err
	}
	result, err := s.db.Exec(ctx, `DELETE FROM acd_library.shares WHERE space=$1 AND token_hash=$2`, a.Space, shareDigest(token))
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ReadShare(ctx context.Context, token string) (Artifact, []byte, error) {
	return s.readArtifactRow(ctx, s.db.QueryRow(ctx, `SELECT `+artifactColumns+` FROM acd_library.artifacts a
     WHERE (a.expires IS NULL OR a.expires>now()) AND EXISTS (
         SELECT 1 FROM acd_library.shares sh WHERE sh.token_hash=$1 AND sh.expires>now()
             AND sh.space=a.space AND sh.artifact_id=a.id
     )`, shareDigest(token)))
}
