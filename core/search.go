package core

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func (s *Store) Search(ctx context.Context, p Principal, spaceID string, in SearchInput) (SearchPage, error) {
	if err := checkPrincipal(p); err != nil {
		return SearchPage{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return SearchPage{}, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return SearchPage{}, err
	}
	query := strings.TrimSpace(in.Query)
	if len(query) > 512 || !utf8.ValidString(query) || strings.IndexFunc(query, unicode.IsControl) != -1 {
		return SearchPage{}, invalidf("query is invalid")
	}
	var prefix string
	if in.Prefix != "" {
		prefix, err = NormalizePath(in.Prefix)
		if err != nil {
			return SearchPage{}, err
		}
	}
	metadata, err := ValidateSearchMetadata(in.Metadata)
	if err != nil {
		return SearchPage{}, err
	}
	if query == "" && prefix == "" && len(metadata) == 0 {
		return SearchPage{}, invalidf("query, prefix or metadata filter is required")
	}
	metadataJSON := []byte("{}")
	if len(metadata) > 0 {
		metadataJSON, err = CanonicalMetadata(metadata)
		if err != nil {
			return SearchPage{}, err
		}
	}
	queryHash := fingerprint(struct {
		Query    string         `json:"query"`
		Prefix   string         `json:"prefix"`
		Metadata map[string]any `json:"metadata"`
	}{query, prefix, metadata})
	limit, err := pageLimit(in.Limit)
	if err != nil {
		return SearchPage{}, err
	}
	cursor, err := decodeCursor(in.Cursor, "search", spaceID)
	if err != nil {
		return SearchPage{}, err
	}
	if cursor != nil && cursor.Query != queryHash {
		return SearchPage{}, invalidf("cursor belongs to another search")
	}

	args := []any{spaceID}
	filter := ` AND f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at > clock_timestamp())
		AND sd.version_id=f.head_version_id`
	if query != "" {
		args = append(args, likePattern(query))
		filter += ` AND (sd.name ILIKE $` + strconv.Itoa(len(args)) + ` ESCAPE '!'
			OR sd.path ILIKE $` + strconv.Itoa(len(args)) + ` ESCAPE '!'
			OR sd.body ILIKE $` + strconv.Itoa(len(args)) + ` ESCAPE '!')`
	}
	if prefix != "" && prefix != "/" {
		args = append(args, prefix)
		n := strconv.Itoa(len(args))
		filter += ` AND (sd.path=$` + n + ` OR left(sd.path,char_length($` + n + `)+1)=$` + n + ` || '/')`
	}
	if len(metadata) > 0 {
		args = append(args, string(metadataJSON))
		filter += ` AND sd.metadata @> $` + strconv.Itoa(len(args)) + `::jsonb`
	}
	if cursor != nil {
		args = append(args, cursor.Path, cursor.ID)
		filter += ` AND (sd.path,sd.file_id) > ($` + strconv.Itoa(len(args)-1) + `,$` + strconv.Itoa(len(args)) + `)`
	}
	sql := `SELECT sd.file_id,sd.name,sd.path,sd.version_id,v.seq,v.blob_hash,v.size,sd.media_type,
		v.author,v.created_at,sd.indexed,sd.metadata::text
		FROM acd.search_docs sd
		JOIN acd.files f ON f.space_id=sd.space_id AND f.entry_id=sd.file_id
		JOIN acd.versions v ON v.space_id=sd.space_id AND v.file_id=sd.file_id AND v.id=sd.version_id
		WHERE sd.space_id=$1` + filter + ` ORDER BY sd.path,sd.file_id LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit+1)
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return SearchPage{}, err
	}
	defer rows.Close()
	out := SearchPage{Hits: []SearchHit{}}
	for rows.Next() {
		var (
			hit      SearchHit
			metadata []byte
		)
		if err = rows.Scan(&hit.FileID, &hit.Name, &hit.Path, &hit.VersionID, &hit.Seq, &hit.Hash,
			&hit.Size, &hit.MediaType, &hit.Author, &hit.CreatedAt, &hit.Indexed, &metadata); err != nil {
			return SearchPage{}, err
		}
		if err = json.Unmarshal(metadata, &hit.Metadata); err != nil {
			return SearchPage{}, err
		}
		if hit.Metadata == nil {
			hit.Metadata = map[string]any{}
		}
		hit.SpaceID = spaceID
		out.Hits = append(out.Hits, hit)
	}
	if err = rows.Err(); err != nil {
		return SearchPage{}, err
	}
	if len(out.Hits) > limit {
		out.Hits = out.Hits[:limit]
		last := out.Hits[limit-1]
		out.NextCursor = encodeCursor(pageCursor{Kind: "search", Space: spaceID, Query: queryHash,
			Path: last.Path, ID: last.FileID})
	}
	return out, nil
}

func likePattern(q string) string {
	r := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return "%" + r.Replace(q) + "%"
}
