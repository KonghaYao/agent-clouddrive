package core

import (
	"encoding/json"
	"time"
)

// Principal is an authenticated identity plus the service-level permission
// resolved from static configuration. Space-level roles are read from the DB.
type Principal struct {
	ID          string
	CreateSpace bool
}

// Role is a space-scoped permission. Roles are ordered reader < writer < owner.
type Role string

const (
	RoleReader Role = "reader"
	RoleWriter Role = "writer"
	RoleOwner  Role = "owner"
)

func roleLevel(r Role) int {
	switch r {
	case RoleReader:
		return 1
	case RoleWriter:
		return 2
	case RoleOwner:
		return 3
	}
	return 0
}

func roleAtLeast(have, want Role) bool { return roleLevel(have) >= roleLevel(want) }

type Space struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Mode      string    `json:"mode"`
	Folders   []string  `json:"folders,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type SpaceInput struct {
	RequestID string   `json:"request_id"`
	Name      string   `json:"name"`
	Mode      string   `json:"mode"`
	Folders   []string `json:"folders,omitempty"`
}

type Grant struct {
	ActorID   string    `json:"actor_id"`
	SpaceID   string    `json:"space_id"`
	Role      Role      `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

type FileHead struct {
	VersionID string     `json:"version_id"`
	Seq       int64      `json:"seq"`
	Hash      string     `json:"hash"`
	Size      int64      `json:"size"`
	MediaType string     `json:"media_type"`
	Author    string     `json:"author"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Entry is a folder or a file in the unified per-space namespace.
type Entry struct {
	ID        string    `json:"id"`
	SpaceID   string    `json:"space_id"`
	ParentID  string    `json:"parent_id,omitempty"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Revision  int64     `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	File      *FileHead `json:"file,omitempty"`
}

type EntryPage struct {
	Entries    []Entry `json:"entries"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

type File struct {
	ID         string         `json:"id"`
	SpaceID    string         `json:"space_id"`
	ParentID   string         `json:"parent_id,omitempty"`
	Name       string         `json:"name"`
	Path       string         `json:"path"`
	Revision   int64          `json:"revision"`
	Metadata   map[string]any `json:"metadata"`
	ExpiresAt  *time.Time     `json:"expires_at,omitempty"`
	DeletedAt  *time.Time     `json:"deleted_at,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Head       Version        `json:"head"`
	MediaType  string         `json:"media_type"`
	Indexed    bool           `json:"indexed"`
	IndexState string         `json:"index_state"`
}

type Version struct {
	ID        string    `json:"id"`
	SpaceID   string    `json:"space_id"`
	FileID    string    `json:"file_id"`
	Seq       int64     `json:"seq"`
	Hash      string    `json:"hash"`
	Size      int64     `json:"size"`
	MediaType string    `json:"media_type"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

type VersionPage struct {
	Versions   []Version `json:"versions"`
	NextCursor string    `json:"next_cursor,omitempty"`
}

type SourceVersion struct {
	SpaceID   string `json:"space_id"`
	VersionID string `json:"version_id"`
}

// WriteInput is the single content-write operation used for raw bytes and
// fixed-version copies. Path creates; FileID+BaseVersion updates. Exactly one
// of HasData or Source is provided.
type WriteInput struct {
	RequestID   string
	Path        string
	FileID      string
	BaseVersion string
	Data        []byte
	HasData     bool
	Source      *SourceVersion
	TTLSeconds  *int64
	ExpiresAt   *time.Time
	Metadata    map[string]any
}

type WriteResult struct {
	SpaceID   string `json:"space_id"`
	FileID    string `json:"file_id"`
	VersionID string `json:"version_id"`
	Path      string `json:"path"`
	Seq       int64  `json:"seq"`
	Hash      string `json:"hash"`
	Size      int64  `json:"size"`
}

type FolderInput struct {
	Path string `json:"path"`
}

type FolderPatch struct {
	Revision int64  `json:"revision"`
	Path     string `json:"path"`
}

type FilePatch struct {
	Revision    int64
	Path        *string
	Metadata    json.RawMessage
	ExpiresAt   *time.Time
	ClearExpiry bool
}

type ListOptions struct {
	Cursor string
	Limit  int
}

type SearchInput struct {
	Query    string
	Prefix   string
	Metadata map[string]any
	Cursor   string
	Limit    int
}

type SearchHit struct {
	FileID    string         `json:"file_id"`
	SpaceID   string         `json:"space_id"`
	Name      string         `json:"name"`
	Path      string         `json:"path"`
	VersionID string         `json:"version_id"`
	Seq       int64          `json:"seq"`
	Hash      string         `json:"hash"`
	Size      int64          `json:"size"`
	MediaType string         `json:"media_type"`
	Author    string         `json:"author"`
	CreatedAt time.Time      `json:"created_at"`
	Indexed   bool           `json:"indexed"`
	Metadata  map[string]any `json:"metadata"`
}

type SearchPage struct {
	Hits       []SearchHit `json:"hits"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

type ShareInput struct {
	FileID     string `json:"file_id"`
	VersionID  string `json:"version_id"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

type Share struct {
	ID        string     `json:"id"`
	SpaceID   string     `json:"space_id"`
	FileID    string     `json:"file_id"`
	VersionID string     `json:"version_id"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// ShareCreated includes the bearer token. The token is returned only once and
// is never persisted in plaintext.
type ShareCreated struct {
	Share
	Token string `json:"token"`
}

type SharedDownload struct {
	Share   Share
	Version Version
	Name    string
	Data    []byte
}

type GCItem struct {
	Hash      string    `json:"hash"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
	Origin    string    `json:"origin,omitempty"`
}

type GCReport struct {
	DryRun     bool     `json:"dry_run"`
	Grace      string   `json:"grace"`
	Candidates []GCItem `json:"candidates"`
	Adopted    int      `json:"adopted,omitempty"`
	Deleted    int      `json:"deleted"`
	Reclaimed  int64    `json:"reclaimed_bytes"`
	Skipped    int      `json:"skipped"`
	Errors     []string `json:"errors,omitempty"`
}

type ReindexReport struct {
	Scanned int      `json:"scanned"`
	Updated int      `json:"updated"`
	Skipped int      `json:"skipped"`
	Removed int      `json:"removed"`
	Errors  []string `json:"errors,omitempty"`
}

type InspectReport struct {
	Spaces    int   `json:"spaces"`
	Folders   int   `json:"folders"`
	Files     int   `json:"files"`
	LiveFiles int   `json:"live_files"`
	Versions  int   `json:"versions"`
	Blobs     int   `json:"blobs"`
	Shares    int   `json:"shares"`
	Requests  int   `json:"requests"`
	Orphans   int   `json:"orphan_blobs"`
	TotalSize int64 `json:"total_blob_bytes"`
}

type VerifyReport struct {
	Checked int      `json:"checked"`
	Failed  int      `json:"failed"`
	Errors  []string `json:"errors,omitempty"`
}
