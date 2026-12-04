package core

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Store) ListEntries(ctx context.Context, p Principal, spaceID, parentID string, opts ListOptions) (EntryPage, error) {
	if err := checkPrincipal(p); err != nil {
		return EntryPage{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return EntryPage{}, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return EntryPage{}, err
	}
	var parent any
	var parentKey string
	if parentID == "" {
		var rootID string
		err = s.db.QueryRow(ctx, `SELECT id FROM acd.entries WHERE space_id=$1 AND parent_id IS NULL`, spaceID).Scan(&rootID)
		if errors.Is(err, pgx.ErrNoRows) {
			return EntryPage{}, ErrNotFound
		}
		if err != nil {
			return EntryPage{}, err
		}
		parent = rootID
		parentKey = rootID
	} else {
		if !validID(parentID) {
			return EntryPage{}, invalidf("parent_id is invalid")
		}
		var exists bool
		if err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries
			WHERE space_id=$1 AND id=$2 AND kind='folder')`, spaceID, parentID).Scan(&exists); err != nil {
			return EntryPage{}, err
		}
		if !exists {
			return EntryPage{}, ErrNotFound
		}
		parent = parentID
		parentKey = parentID
	}
	limit, err := pageLimit(opts.Limit)
	if err != nil {
		return EntryPage{}, err
	}
	cursor, err := decodeCursor(opts.Cursor, "entries", spaceID)
	if err != nil {
		return EntryPage{}, err
	}
	if cursor != nil && cursor.Parent != parentKey {
		return EntryPage{}, invalidf("cursor belongs to another parent")
	}
	args := []any{spaceID, parent}
	query := `SELECT e.id,e.space_id,coalesce(e.parent_id,''),e.kind,e.name,e.path,e.revision,e.created_at,
		f.content_type,f.expires_at,
		v.id,v.seq,v.blob_hash,v.size,v.media_type,v.author,v.created_at
		FROM acd.entries e
		LEFT JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
		LEFT JOIN acd.versions v ON v.space_id=f.space_id AND v.file_id=f.entry_id AND v.id=f.head_version_id
		WHERE e.space_id=$1 AND e.parent_id IS NOT DISTINCT FROM $2
		AND (e.kind='folder' OR (f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())))`
	if cursor != nil {
		query += ` AND (CASE WHEN e.kind='folder' THEN 0 ELSE 1 END, e.name, e.id) > ($3,$4,$5)`
		args = append(args, cursor.Rank, cursor.Name, cursor.ID)
	}
	query += ` ORDER BY CASE WHEN e.kind='folder' THEN 0 ELSE 1 END, e.name, e.id LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return EntryPage{}, err
	}
	defer rows.Close()
	out := EntryPage{Entries: []Entry{}}
	for rows.Next() {
		var (
			item                 Entry
			created              time.Time
			contentType          *string
			expires              *time.Time
			headID, hash, author *string
			seq, size            *int64
			mediaType            *string
			headCreated          *time.Time
		)
		if err = rows.Scan(&item.ID, &item.SpaceID, &item.ParentID, &item.Kind, &item.Name, &item.Path,
			&item.Revision, &created, &contentType, &expires,
			&headID, &seq, &hash, &size, &mediaType, &author, &headCreated); err != nil {
			return EntryPage{}, err
		}
		item.CreatedAt = created
		if item.Kind == "file" && headID != nil && seq != nil && hash != nil && size != nil && author != nil && headCreated != nil {
			effective := ""
			if contentType != nil {
				effective = *contentType
			}
			item.File = &FileHead{
				VersionID: *headID, Seq: *seq, Hash: *hash, Size: *size,
				MediaType: effective, Author: *author, CreatedAt: *headCreated,
				ExpiresAt: expires,
			}
		}
		out.Entries = append(out.Entries, item)
	}
	if err = rows.Err(); err != nil {
		return EntryPage{}, err
	}
	if len(out.Entries) > limit {
		out.Entries = out.Entries[:limit]
		last := out.Entries[limit-1]
		rank := 0
		if last.Kind == "file" {
			rank = 1
		}
		out.NextCursor = encodeCursor(pageCursor{
			Kind: "entries", Space: spaceID, Parent: parentKey,
			Rank: rank, Name: last.Name, ID: last.ID,
		})
	}
	return out, nil
}

func (s *Store) ResolveEntry(ctx context.Context, p Principal, spaceID, rawPath string) (Entry, error) {
	if err := checkPrincipal(p); err != nil {
		return Entry{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return Entry{}, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return Entry{}, err
	}
	path, err := NormalizePath(rawPath)
	if err != nil {
		return Entry{}, err
	}
	return s.entryAtPath(ctx, s.db, spaceID, path)
}

func (s *Store) entryAtPath(ctx context.Context, q dbtx, spaceID, path string) (Entry, error) {
	var (
		item                 Entry
		created              time.Time
		contentType          *string
		expires              *time.Time
		headID, hash, author *string
		seq, size            *int64
		mediaType            *string
		headCreated          *time.Time
		live                 bool
	)
	err := q.QueryRow(ctx, `SELECT e.id,e.space_id,coalesce(e.parent_id,''),e.kind,e.name,e.path,e.revision,e.created_at,
		f.content_type,f.expires_at,
		(f.entry_id IS NULL OR (f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp()))) AS live,
		v.id,v.seq,v.blob_hash,v.size,v.media_type,v.author,v.created_at
		FROM acd.entries e
		LEFT JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
		LEFT JOIN acd.versions v ON v.space_id=f.space_id AND v.file_id=f.entry_id AND v.id=f.head_version_id
		WHERE e.space_id=$1 AND e.path=$2`, spaceID, path).
		Scan(&item.ID, &item.SpaceID, &item.ParentID, &item.Kind, &item.Name, &item.Path, &item.Revision, &created,
			&contentType, &expires, &live, &headID, &seq, &hash, &size, &mediaType, &author, &headCreated)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotFound
	}
	if err != nil {
		return Entry{}, err
	}
	if item.Kind == "file" && !live {
		return Entry{}, ErrNotFound
	}
	item.CreatedAt = created
	if item.Kind == "file" {
		effective := ""
		if contentType != nil {
			effective = *contentType
		}
		if headID != nil && seq != nil && hash != nil && size != nil && author != nil && headCreated != nil {
			item.File = &FileHead{VersionID: *headID, Seq: *seq, Hash: *hash, Size: *size,
				MediaType: effective, Author: *author, CreatedAt: *headCreated, ExpiresAt: expires}
		}
	}
	return item, nil
}

func (s *Store) GetFile(ctx context.Context, p Principal, spaceID, fileID string) (File, error) {
	if err := checkPrincipal(p); err != nil {
		return File{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return File{}, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return File{}, err
	}
	if !validID(fileID) {
		return File{}, invalidf("file_id is invalid")
	}
	return s.getFile(ctx, s.db, spaceID, fileID)
}

func (s *Store) getFile(ctx context.Context, q dbtx, spaceID, fileID string) (File, error) {
	var (
		out                 File
		metadata            []byte
		expires             *time.Time
		created, updated    time.Time
		headID, hash, media string
		author              string
		seq, size           int64
		headCreated         time.Time
		indexed             *bool
		live                bool
	)
	err := q.QueryRow(ctx, `SELECT e.id,e.space_id,coalesce(e.parent_id,''),e.name,e.path,e.revision,
		f.metadata,f.expires_at,f.created_at,f.updated_at,f.content_type,
		(f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())) AS live,
		v.id,v.seq,v.blob_hash,v.size,v.media_type,v.author,v.created_at,sd.indexed
		FROM acd.entries e JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
		JOIN acd.versions v ON v.space_id=f.space_id AND v.file_id=f.entry_id AND v.id=f.head_version_id
		LEFT JOIN acd.search_docs sd ON sd.space_id=f.space_id AND sd.file_id=f.entry_id
		WHERE e.space_id=$1 AND e.id=$2 AND e.kind='file'`, spaceID, fileID).
		Scan(&out.ID, &out.SpaceID, &out.ParentID, &out.Name, &out.Path, &out.Revision,
			&metadata, &expires, &created, &updated, &out.MediaType, &live,
			&headID, &seq, &hash, &size, &media, &author, &headCreated, &indexed)
	if errors.Is(err, pgx.ErrNoRows) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, err
	}
	if !live {
		return File{}, ErrNotFound
	}
	if err = json.Unmarshal(metadata, &out.Metadata); err != nil {
		return File{}, err
	}
	if out.Metadata == nil {
		out.Metadata = map[string]any{}
	}
	out.ExpiresAt = expires
	out.CreatedAt = created
	out.UpdatedAt = updated
	out.Head = Version{ID: headID, SpaceID: spaceID, FileID: fileID, Seq: seq, Hash: hash,
		Size: size, MediaType: media, Author: author, CreatedAt: headCreated}
	out.Indexed = indexed != nil && *indexed
	out.IndexState = "not_extracted"
	if out.Indexed {
		out.IndexState = "extracted"
	}
	return out, nil
}

func (s *Store) ListVersions(ctx context.Context, p Principal, spaceID, fileID string, opts ListOptions) (VersionPage, error) {
	if err := checkPrincipal(p); err != nil {
		return VersionPage{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return VersionPage{}, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return VersionPage{}, err
	}
	if !validID(fileID) {
		return VersionPage{}, invalidf("file_id is invalid")
	}
	var exists bool
	err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.entries e JOIN acd.files f
		ON f.space_id=e.space_id AND f.entry_id=e.id
		WHERE e.space_id=$1 AND e.id=$2 AND e.kind='file'
		AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp()))`,
		spaceID, fileID).Scan(&exists)
	if err != nil {
		return VersionPage{}, err
	}
	if !exists {
		return VersionPage{}, ErrNotFound
	}
	limit, err := pageLimit(opts.Limit)
	if err != nil {
		return VersionPage{}, err
	}
	cursor, err := decodeCursor(opts.Cursor, "versions", spaceID)
	if err != nil {
		return VersionPage{}, err
	}
	if cursor != nil && cursor.File != fileID {
		return VersionPage{}, invalidf("cursor belongs to another file")
	}
	args := []any{spaceID, fileID}
	query := `SELECT id,space_id,file_id,seq,blob_hash,size,media_type,author,created_at
		FROM acd.versions WHERE space_id=$1 AND file_id=$2`
	if cursor != nil {
		query += ` AND (seq,id) < ($3,$4)`
		args = append(args, cursor.Seq, cursor.ID)
	}
	query += ` ORDER BY seq DESC,id DESC LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return VersionPage{}, err
	}
	defer rows.Close()
	out := VersionPage{Versions: []Version{}}
	for rows.Next() {
		var item Version
		if err = rows.Scan(&item.ID, &item.SpaceID, &item.FileID, &item.Seq, &item.Hash, &item.Size,
			&item.MediaType, &item.Author, &item.CreatedAt); err != nil {
			return VersionPage{}, err
		}
		out.Versions = append(out.Versions, item)
	}
	if err = rows.Err(); err != nil {
		return VersionPage{}, err
	}
	if len(out.Versions) > limit {
		out.Versions = out.Versions[:limit]
		last := out.Versions[limit-1]
		out.NextCursor = encodeCursor(pageCursor{Kind: "versions", Space: spaceID, File: fileID, Seq: last.Seq, ID: last.ID})
	}
	return out, nil
}

func (s *Store) ReadVersion(ctx context.Context, p Principal, spaceID, versionID string) (Version, []byte, error) {
	if err := checkPrincipal(p); err != nil {
		return Version{}, nil, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return Version{}, nil, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return Version{}, nil, err
	}
	if !validID(versionID) {
		return Version{}, nil, invalidf("version_id is invalid")
	}
	version, err := s.version(ctx, s.db, spaceID, versionID, true)
	if err != nil {
		return Version{}, nil, err
	}
	data, err := s.blobs.Get(ctx, version.Hash)
	if err != nil {
		return Version{}, nil, temporaryf("version content is unavailable")
	}
	if int64(len(data)) != version.Size {
		return Version{}, nil, temporaryf("version content is incomplete")
	}
	return version, data, nil
}

func (s *Store) version(ctx context.Context, q dbtx, spaceID, versionID string, requireLive bool) (Version, error) {
	var item Version
	query := `SELECT v.id,v.space_id,v.file_id,v.seq,v.blob_hash,v.size,v.media_type,v.author,v.created_at
		FROM acd.versions v JOIN acd.files f ON f.space_id=v.space_id AND f.entry_id=v.file_id
		WHERE v.space_id=$1 AND v.id=$2`
	if requireLive {
		query += ` AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())`
	}
	err := q.QueryRow(ctx, query, spaceID, versionID).Scan(&item.ID, &item.SpaceID, &item.FileID,
		&item.Seq, &item.Hash, &item.Size, &item.MediaType, &item.Author, &item.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, ErrNotFound
	}
	return item, err
}
