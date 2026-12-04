package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core/index"
	"github.com/jackc/pgx/v5"
)

type writeFingerprint struct {
	Path          string `json:"path,omitempty"`
	FileID        string `json:"file_id,omitempty"`
	BaseVersion   string `json:"base_version,omitempty"`
	SourceSpace   string `json:"source_space,omitempty"`
	SourceVersion string `json:"source_version,omitempty"`
	Hash          string `json:"hash,omitempty"`
	TTLSeconds    *int64 `json:"ttl_seconds,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	Metadata      string `json:"metadata"`
}

// Write publishes content as a new file or a new immutable version. It is the
// only content-write path for REST, MCP and cross-space copies.
func (s *Store) Write(ctx context.Context, p Principal, spaceID string, in WriteInput) (WriteResult, error) {
	if err := checkPrincipal(p); err != nil {
		return WriteResult{}, err
	}
	if !validID(spaceID) {
		return WriteResult{}, ErrNotFound
	}
	if !validRequestID(in.RequestID) {
		return WriteResult{}, invalidf("request_id is required")
	}
	if (in.Path == "") == (in.FileID == "") {
		return WriteResult{}, invalidf("exactly one of path or file_id is required")
	}
	if in.HasData == (in.Source != nil) {
		return WriteResult{}, invalidf("exactly one of data or source_version is required")
	}
	var path string
	if in.Path != "" {
		var err error
		path, err = NormalizePath(in.Path)
		if err != nil {
			return WriteResult{}, err
		}
		if path == "/" {
			return WriteResult{}, invalidf("a file cannot replace the root folder")
		}
		if in.BaseVersion != "" {
			return WriteResult{}, invalidf("base_version is only valid for file updates")
		}
	} else {
		if !validID(in.FileID) || !validID(in.BaseVersion) {
			return WriteResult{}, invalidf("file_id and base_version are required")
		}
	}
	if in.HasData && len(in.Data) > MaxBytes {
		return WriteResult{}, conflictf(ErrTooLarge, "content exceeds %d bytes", MaxBytes)
	}
	if in.Source != nil {
		if !validID(in.Source.SpaceID) || !validID(in.Source.VersionID) {
			return WriteResult{}, invalidf("source_version is invalid")
		}
	}
	if in.TTLSeconds != nil {
		if *in.TTLSeconds <= 0 || *in.TTLSeconds > 365*24*3600 {
			return WriteResult{}, invalidf("ttl_seconds must be between 1 and 31536000")
		}
		if in.ExpiresAt != nil {
			return WriteResult{}, invalidf("ttl_seconds and expires_at are mutually exclusive")
		}
	}
	if in.ExpiresAt != nil && !in.ExpiresAt.After(time.Now()) {
		return WriteResult{}, invalidf("expires_at must be in the future")
	}
	metadataJSON := []byte("{}")
	if in.Metadata != nil {
		var err error
		metadataJSON, err = CanonicalMetadata(in.Metadata)
		if err != nil {
			return WriteResult{}, err
		}
	}
	var hash string
	if in.HasData {
		sum := sha256.Sum256(in.Data)
		hash = hex.EncodeToString(sum[:])
	}
	fp := fingerprint(writeFingerprint{
		Path: path, FileID: in.FileID, BaseVersion: in.BaseVersion,
		SourceSpace: sourceSpace(in), SourceVersion: sourceVersion(in),
		Hash: hash, TTLSeconds: in.TTLSeconds, ExpiresAt: formatOptionalTime(in.ExpiresAt),
		Metadata: string(metadataJSON),
	})

	// Target authorization is checked before replay so a revoked writer cannot
	// use an old request key. Source authorization is deliberately not checked
	// on replay; the original commit already satisfied it.
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return WriteResult{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return WriteResult{}, err
	}
	var out WriteResult
	if ok, err := replay(ctx, s.db, p.ID, in.RequestID, opFileWrite, spaceID, fp, &out); err != nil || ok {
		return out, err
	}

	content := in.Data
	if in.Source != nil {
		var err error
		hash, _, content, err = s.loadSource(ctx, p, *in.Source)
		if err != nil {
			return WriteResult{}, err
		}
	} else {
		if _, err := s.blobs.Put(ctx, content); err != nil {
			return WriteResult{}, temporaryf("content could not be stored")
		}
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return WriteResult{}, err
	}
	defer tx.Rollback(context.Background())
	if err = lockRequest(ctx, tx, p.ID, in.RequestID); err != nil {
		return WriteResult{}, err
	}
	if ok, err := replay(ctx, tx, p.ID, in.RequestID, opFileWrite, spaceID, fp, &out); err != nil || ok {
		return out, err
	}
	policy, err = s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return WriteResult{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return WriteResult{}, err
	}

	// Serialize with GC on this exact content. After the lock, a physical blob
	// deleted by a racing collector is restored before any version can point to
	// it.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:blob:"+hash); err != nil {
		return WriteResult{}, err
	}
	if err = s.pinBlob(ctx, tx, hash, int64(len(content)), content); err != nil {
		return WriteResult{}, err
	}

	if in.FileID == "" {
		out, err = s.createFile(ctx, tx, p, spaceID, path, hash, content, metadataJSON, in, policy)
	} else {
		out, err = s.updateFile(ctx, tx, p, spaceID, in.FileID, in.BaseVersion, hash, content, in, policy)
	}
	if err != nil {
		return WriteResult{}, err
	}
	if err = storeRequest(ctx, tx, p.ID, in.RequestID, opFileWrite, spaceID, fp, out); err != nil {
		return WriteResult{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return WriteResult{}, err
	}
	return out, nil
}

func (s *Store) createFile(ctx context.Context, tx pgx.Tx, p Principal, spaceID, path, hash string,
	content []byte, metadataJSON []byte, in WriteInput, policy spacePolicy) (WriteResult, error) {
	if err := lockTree(ctx, tx, spaceID); err != nil {
		return WriteResult{}, err
	}
	parentPath := ParentPath(path)
	var parentID string
	err := tx.QueryRow(ctx, `SELECT id FROM acd.entries WHERE space_id=$1 AND path=$2 AND kind='folder'`,
		spaceID, parentPath).Scan(&parentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return WriteResult{}, ErrNotFound
	}
	if err != nil {
		return WriteResult{}, err
	}
	if policy.Mode == "fixed" {
		allowed, err := s.fixedFolderAllowed(ctx, tx, spaceID, parentPath)
		if err != nil {
			return WriteResult{}, err
		}
		if !allowed {
			return WriteResult{}, forbiddenf("target folder is outside the fixed template")
		}
	}
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries WHERE space_id=$1 AND path=$2)`,
		spaceID, path).Scan(&exists); err != nil {
		return WriteResult{}, err
	}
	if exists {
		return WriteResult{}, conflictf(ErrPathConflict, "path already exists")
	}
	if s.testHookBeforeCommit != nil {
		if err := s.testHookBeforeCommit(ctx); err != nil {
			return WriteResult{}, err
		}
	}
	// Re-check authorization and the namespace after an injected pause.
	policy, err = s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return WriteResult{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return WriteResult{}, err
	}
	if policy.Mode == "fixed" {
		allowed, err := s.fixedFolderAllowed(ctx, tx, spaceID, parentPath)
		if err != nil {
			return WriteResult{}, err
		}
		if !allowed {
			return WriteResult{}, forbiddenf("target folder is outside the fixed template")
		}
	}
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries WHERE space_id=$1 AND path=$2)`,
		spaceID, path).Scan(&exists); err != nil {
		return WriteResult{}, err
	}
	if exists {
		return WriteResult{}, conflictf(ErrPathConflict, "path already exists")
	}
	if in.Source != nil {
		if err = s.recheckSource(ctx, tx, p, *in.Source, hash); err != nil {
			return WriteResult{}, err
		}
	}

	expires := in.ExpiresAt
	if in.TTLSeconds != nil {
		if err = tx.QueryRow(ctx, `SELECT clock_timestamp() + make_interval(secs => $1::double precision)`, *in.TTLSeconds).Scan(&expires); err != nil {
			return WriteResult{}, err
		}
	}
	entryID := newID()
	versionID := newID()
	name := BaseName(path)
	body, indexed, mediaType := index.Extract(name, content)
	var createdAt time.Time
	err = tx.QueryRow(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision)
		VALUES($1,$2,$3,'file',$4,$5,1) RETURNING created_at`,
		entryID, spaceID, parentID, name, path).Scan(&createdAt)
	if isUniqueViolation(err) {
		return WriteResult{}, conflictf(ErrPathConflict, "path already exists")
	}
	if err != nil {
		return WriteResult{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO acd.files(entry_id,space_id,expires_at,metadata,content_type)
		VALUES($1,$2,$3,$4::jsonb,$5)`, entryID, spaceID, expires, string(metadataJSON), mediaType); err != nil {
		return WriteResult{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO acd.versions(id,space_id,file_id,seq,blob_hash,size,media_type,author,
		source_space_id,source_version_id) VALUES($1,$2,$3,1,$4,$5,$6,$7,$8,$9)`,
		versionID, spaceID, entryID, hash, len(content), mediaType, p.ID,
		sourceSpace(in), sourceVersion(in)); err != nil {
		return WriteResult{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE acd.files SET head_version_id=$3,updated_at=clock_timestamp()
		WHERE space_id=$1 AND entry_id=$2`, spaceID, entryID, versionID); err != nil {
		return WriteResult{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO acd.search_docs(space_id,file_id,version_id,name,path,body,indexed,media_type,metadata)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb)`,
		spaceID, entryID, versionID, name, path, body, indexed, mediaType, string(metadataJSON)); err != nil {
		return WriteResult{}, err
	}
	return WriteResult{SpaceID: spaceID, FileID: entryID, VersionID: versionID, Path: path,
		Seq: 1, Hash: hash, Size: int64(len(content))}, nil
}

func (s *Store) updateFile(ctx context.Context, tx pgx.Tx, p Principal, spaceID, fileID, baseVersion, hash string,
	content []byte, in WriteInput, policy spacePolicy) (WriteResult, error) {
	var (
		path         string
		name         string
		revision     int64
		head         string
		metadataJSON []byte
		deleted      *time.Time
		expires      *time.Time
		live         bool
	)
	err := tx.QueryRow(ctx, `SELECT e.path,e.name,e.revision,f.head_version_id,f.metadata::text,
		f.deleted_at,f.expires_at,
		(f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())) AS live
		FROM acd.entries e JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
		WHERE e.space_id=$1 AND e.id=$2 AND e.kind='file' FOR UPDATE OF e,f`, spaceID, fileID).
		Scan(&path, &name, &revision, &head, &metadataJSON, &deleted, &expires, &live)
	if errors.Is(err, pgx.ErrNoRows) {
		return WriteResult{}, ErrNotFound
	}
	if err != nil {
		return WriteResult{}, err
	}
	if deleted != nil || !live {
		return WriteResult{}, ErrNotFound
	}
	if head != baseVersion {
		return WriteResult{}, conflictf(ErrVersionConflict, "base_version does not match the current head")
	}
	// An update may replace metadata and adjust expiry. Omitted properties keep
	// their stored value; metadata is always a full replacement when present.
	newMetadataJSON := metadataJSON
	if in.Metadata != nil {
		newMetadataJSON, err = CanonicalMetadata(in.Metadata)
		if err != nil {
			return WriteResult{}, err
		}
	}
	newExpires := expires
	if in.TTLSeconds != nil {
		if err = tx.QueryRow(ctx, `SELECT clock_timestamp() + make_interval(secs => $1::double precision)`, *in.TTLSeconds).Scan(&newExpires); err != nil {
			return WriteResult{}, err
		}
	} else if in.ExpiresAt != nil {
		newExpires = in.ExpiresAt
	}
	if s.testHookBeforeCommit != nil {
		if err := s.testHookBeforeCommit(ctx); err != nil {
			return WriteResult{}, err
		}
	}
	// Re-check target role and source access after the injected pause. This is
	// the commit-time authorization check for cross-space copies.
	policy, err = s.policy(ctx, tx, p.ID, spaceID)
	if err != nil {
		return WriteResult{}, err
	}
	if err = requireRole(policy, RoleWriter); err != nil {
		return WriteResult{}, err
	}
	if in.Source != nil {
		if err = s.recheckSource(ctx, tx, p, *in.Source, hash); err != nil {
			return WriteResult{}, err
		}
	}
	var seq int64
	if err = tx.QueryRow(ctx, `SELECT coalesce(max(seq),0)+1 FROM acd.versions WHERE file_id=$1`, fileID).Scan(&seq); err != nil {
		return WriteResult{}, err
	}
	body, indexed, mediaType := index.Extract(name, content)
	versionID := newID()
	if _, err = tx.Exec(ctx, `INSERT INTO acd.versions(id,space_id,file_id,seq,blob_hash,size,media_type,author,
		source_space_id,source_version_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		versionID, spaceID, fileID, seq, hash, len(content), mediaType, p.ID,
		sourceSpace(in), sourceVersion(in)); err != nil {
		return WriteResult{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE acd.entries SET revision=revision+1
		WHERE space_id=$1 AND id=$2 AND revision=$3 AND kind='file'`, spaceID, fileID, revision)
	if err != nil {
		return WriteResult{}, err
	}
	if result.RowsAffected() == 0 {
		return WriteResult{}, conflictf(ErrVersionConflict, "file revision changed")
	}
	result, err = tx.Exec(ctx, `UPDATE acd.files SET head_version_id=$3,content_type=$4,metadata=$5::jsonb,
		expires_at=$6,updated_at=clock_timestamp()
		WHERE space_id=$1 AND entry_id=$2 AND deleted_at IS NULL
		AND (expires_at IS NULL OR expires_at > clock_timestamp())`, spaceID, fileID, versionID, mediaType,
		string(newMetadataJSON), newExpires)
	if err != nil {
		return WriteResult{}, err
	}
	if result.RowsAffected() == 0 {
		return WriteResult{}, ErrNotFound
	}
	if _, err = tx.Exec(ctx, `INSERT INTO acd.search_docs(space_id,file_id,version_id,name,path,body,indexed,media_type,metadata,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,clock_timestamp())
		ON CONFLICT(space_id,file_id) DO UPDATE SET version_id=EXCLUDED.version_id,name=EXCLUDED.name,
		path=EXCLUDED.path,body=EXCLUDED.body,indexed=EXCLUDED.indexed,media_type=EXCLUDED.media_type,
		metadata=EXCLUDED.metadata,updated_at=clock_timestamp()`,
		spaceID, fileID, versionID, name, path, body, indexed, mediaType, string(newMetadataJSON)); err != nil {
		return WriteResult{}, err
	}
	return WriteResult{SpaceID: spaceID, FileID: fileID, VersionID: versionID, Path: path,
		Seq: seq, Hash: hash, Size: int64(len(content))}, nil
}

func (s *Store) loadSource(ctx context.Context, p Principal, src SourceVersion) (string, Version, []byte, error) {
	policy, err := s.policy(ctx, s.db, p.ID, src.SpaceID)
	if err != nil {
		return "", Version{}, nil, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return "", Version{}, nil, err
	}
	version, err := s.version(ctx, s.db, src.SpaceID, src.VersionID, true)
	if err != nil {
		return "", Version{}, nil, err
	}
	if version.Size > MaxBytes {
		return "", Version{}, nil, conflictf(ErrTooLarge, "source version exceeds %d bytes", MaxBytes)
	}
	data, err := s.blobs.Get(ctx, version.Hash)
	if err != nil {
		return "", Version{}, nil, temporaryf("source content is unavailable")
	}
	if int64(len(data)) != version.Size {
		return "", Version{}, nil, temporaryf("source content is incomplete")
	}
	return version.Hash, version, data, nil
}

func (s *Store) recheckSource(ctx context.Context, q dbtx, p Principal, src SourceVersion, hash string) error {
	policy, err := s.policy(ctx, q, p.ID, src.SpaceID)
	if err != nil {
		return err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return err
	}
	version, err := s.version(ctx, q, src.SpaceID, src.VersionID, true)
	if err != nil {
		return err
	}
	if version.Hash != hash {
		return temporaryf("source version changed")
	}
	return nil
}

func (s *Store) pinBlob(ctx context.Context, tx pgx.Tx, hash string, size int64, data []byte) error {
	exists, err := s.blobs.Exists(ctx, hash)
	if err != nil {
		return temporaryf("content store is unavailable")
	}
	if !exists {
		if _, err := s.blobs.Put(ctx, data); err != nil {
			return temporaryf("content could not be stored")
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO acd.blobs(hash,size) VALUES($1,$2)
		ON CONFLICT(hash) DO UPDATE SET size=EXCLUDED.size,updated_at=clock_timestamp()`, hash, size)
	return err
}

func sourceSpace(in WriteInput) string   { return sourceSpacePtr(in.Source) }
func sourceVersion(in WriteInput) string { return sourceVersionPtr(in.Source) }

func sourceSpacePtr(s *SourceVersion) string {
	if s == nil {
		return ""
	}
	return s.SpaceID
}

func sourceVersionPtr(s *SourceVersion) string {
	if s == nil {
		return ""
	}
	return s.VersionID
}

func formatOptionalTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
