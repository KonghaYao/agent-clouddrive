package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Blobs is the immutable content store used by Core. Implementations must
// atomically publish complete objects under their SHA-256 digest.
type Blobs interface {
	Put(context.Context, []byte) (string, error)
	Get(context.Context, string) ([]byte, error)
	Exists(context.Context, string) (bool, error)
	Delete(context.Context, string) error
	Healthy(context.Context) error
}

type dbtx interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Store is the reusable Core implementation. It contains no protocol or
// product-specific concepts.
type Store struct {
	db    *pgxpool.Pool
	blobs Blobs

	// testHookBeforeCommit lets integration tests pause after authorization and
	// lifecycle checks but before the final conditional commit. It is nil in
	// production and never exposed through a protocol.
	testHookBeforeCommit func(context.Context) error
}

func New(db *pgxpool.Pool, blobs Blobs) *Store { return &Store{db: db, blobs: blobs} }

// Pool exposes the underlying pool to the composition root for health checks
// and administrative commands. Core methods remain the supported API.
func (s *Store) Pool() *pgxpool.Pool { return s.db }

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("acd: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

func newToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("acd: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func checkPrincipal(p Principal) error {
	if !validActorID(p.ID) {
		return ErrUnauthorized
	}
	return nil
}

type spacePolicy struct {
	Role     Role
	Mode     string
	Explicit []string
}

func (s *Store) policy(ctx context.Context, q dbtx, actor, spaceID string) (spacePolicy, error) {
	if err := checkPrincipal(Principal{ID: actor}); err != nil {
		return spacePolicy{}, err
	}
	if !validID(spaceID) {
		return spacePolicy{}, ErrNotFound
	}
	var p spacePolicy
	err := q.QueryRow(ctx, `SELECT g.role, s.mode, s.explicit_folders
		FROM acd.grants g JOIN acd.spaces s ON s.id=g.space_id
		WHERE g.actor_id=$1 AND g.space_id=$2`, actor, spaceID).
		Scan(&p.Role, &p.Mode, &p.Explicit)
	if errors.Is(err, pgx.ErrNoRows) {
		return spacePolicy{}, ErrNotFound
	}
	return p, err
}

func requireRole(p spacePolicy, want Role) error {
	if !roleAtLeast(p.Role, want) {
		return forbiddenf("space role %s is required", want)
	}
	return nil
}

// CreateSpace creates a free or fixed space. fixed spaces receive an immutable
// folder template; free spaces start with only a root folder. The creator
// becomes owner.
func (s *Store) CreateSpace(ctx context.Context, p Principal, in SpaceInput) (Space, error) {
	if err := checkPrincipal(p); err != nil {
		return Space{}, err
	}
	if !p.CreateSpace {
		return Space{}, forbiddenf("service permission create_space is required")
	}
	if !validRequestID(in.RequestID) {
		return Space{}, invalidf("request_id is required")
	}
	if in.Name == "" || len(in.Name) > 256 || !utf8.ValidString(in.Name) ||
		strings.TrimSpace(in.Name) != in.Name || strings.IndexFunc(in.Name, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) != -1 {
		return Space{}, invalidf("space name is invalid")
	}
	if in.Mode != "free" && in.Mode != "fixed" {
		return Space{}, invalidf("mode must be free or fixed")
	}
	var tpl templateSet
	if in.Mode == "fixed" {
		var err error
		tpl, err = normalizeTemplate(in.Folders)
		if err != nil {
			return Space{}, err
		}
	} else if len(in.Folders) != 0 {
		return Space{}, invalidf("free spaces do not accept a folder template")
	}
	explicit := tpl.Explicit
	if explicit == nil {
		explicit = []string{}
	}
	fp := fingerprint(struct {
		Name    string   `json:"name"`
		Mode    string   `json:"mode"`
		Folders []string `json:"folders"`
	}{in.Name, in.Mode, explicit})
	var out Space
	if ok, err := replay(ctx, s.db, p.ID, in.RequestID, opSpaceCreate, "", fp, &out); err != nil || ok {
		return out, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Space{}, err
	}
	defer tx.Rollback(context.Background())
	if err = lockRequest(ctx, tx, p.ID, in.RequestID); err != nil {
		return Space{}, err
	}
	if ok, err := replay(ctx, tx, p.ID, in.RequestID, opSpaceCreate, "", fp, &out); err != nil || ok {
		return out, err
	}

	spaceID := newID()
	err = tx.QueryRow(ctx, `INSERT INTO acd.spaces(id,name,mode,explicit_folders)
		VALUES($1,$2,$3,$4) RETURNING created_at`, spaceID, in.Name, in.Mode, explicit).Scan(&out.CreatedAt)
	if err != nil {
		return Space{}, err
	}
	out.ID, out.Name, out.Mode, out.Folders = spaceID, in.Name, in.Mode, explicit

	rootID := newID()
	if _, err = tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision)
		VALUES($1,$2,NULL,'folder','','/',1)`, rootID, spaceID); err != nil {
		return Space{}, err
	}
	folderIDs := map[string]string{"/": rootID}
	if in.Mode == "fixed" {
		for _, path := range tpl.Allowed {
			if path == "/" {
				continue
			}
			parent := ParentPath(path)
			parentID, ok := folderIDs[parent]
			if !ok {
				return Space{}, temporaryf("template parent missing for %s", path)
			}
			id := newID()
			if _, err = tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision)
				VALUES($1,$2,$3,'folder',$4,$5,1)`, id, spaceID, parentID, BaseName(path), path); err != nil {
				return Space{}, err
			}
			folderIDs[path] = id
		}
		for _, path := range tpl.Allowed {
			if _, err = tx.Exec(ctx, `INSERT INTO acd.space_folders(space_id,path,explicit)
				VALUES($1,$2,$3)`, spaceID, path, tpl.ExplicitSet[path]); err != nil {
				return Space{}, err
			}
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO acd.grants(actor_id,space_id,role) VALUES($1,$2,'owner')`, p.ID, spaceID); err != nil {
		return Space{}, err
	}
	if err = storeRequest(ctx, tx, p.ID, in.RequestID, opSpaceCreate, "", fp, out); err != nil {
		return Space{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Space{}, err
	}
	return out, nil
}

func (s *Store) GetSpace(ctx context.Context, p Principal, spaceID string) (Space, error) {
	if err := checkPrincipal(p); err != nil {
		return Space{}, err
	}
	policy, err := s.policy(ctx, s.db, p.ID, spaceID)
	if err != nil {
		return Space{}, err
	}
	if err = requireRole(policy, RoleReader); err != nil {
		return Space{}, err
	}
	var out Space
	err = s.db.QueryRow(ctx, `SELECT id,name,mode,explicit_folders,created_at
		FROM acd.spaces WHERE id=$1`, spaceID).Scan(&out.ID, &out.Name, &out.Mode, &out.Folders, &out.CreatedAt)
	return out, err
}

func (s *Store) ListSpaces(ctx context.Context, p Principal) ([]Space, error) {
	if err := checkPrincipal(p); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT s.id,s.name,s.mode,s.explicit_folders,s.created_at
		FROM acd.spaces s JOIN acd.grants g ON g.space_id=s.id
		WHERE g.actor_id=$1 ORDER BY s.id`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Space{}
	for rows.Next() {
		var item Space
		if err := rows.Scan(&item.ID, &item.Name, &item.Mode, &item.Folders, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func validateGrant(spaceID, actorID string, role Role) error {
	if !validID(spaceID) || !validActorID(actorID) {
		return invalidf("space and actor are required")
	}
	if role != RoleReader && role != RoleWriter && role != RoleOwner {
		return invalidf("role must be reader, writer or owner")
	}
	return nil
}

// lockSpace serializes every grant change for one space. Taking the row lock
// before reading the target grant makes concurrent demotions/revocations of
// two owners observe each other, so the last-owner invariant holds.
func lockSpace(ctx context.Context, tx pgx.Tx, spaceID string) error {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM acd.spaces WHERE id=$1 FOR UPDATE`, spaceID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// requireOwner authorizes the caller inside the grant transaction.
func (s *Store) requireOwner(ctx context.Context, q dbtx, p Principal, spaceID string) error {
	policy, err := s.policy(ctx, q, p.ID, spaceID)
	if err != nil {
		return err
	}
	return requireRole(policy, RoleOwner)
}

func (s *Store) grantTx(ctx context.Context, tx pgx.Tx, spaceID, actorID string, role Role) (Grant, error) {
	var old Role
	err := tx.QueryRow(ctx, `SELECT role FROM acd.grants WHERE space_id=$1 AND actor_id=$2 FOR UPDATE`,
		spaceID, actorID).Scan(&old)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, err
	}
	if old == RoleOwner && role != RoleOwner {
		if err = s.ensureAnotherOwner(ctx, tx, spaceID, actorID); err != nil {
			return Grant{}, err
		}
	}
	var g Grant
	err = tx.QueryRow(ctx, `INSERT INTO acd.grants(actor_id,space_id,role) VALUES($1,$2,$3)
		ON CONFLICT(actor_id,space_id) DO UPDATE SET role=EXCLUDED.role
		RETURNING actor_id,space_id,role,created_at`, actorID, spaceID, role).
		Scan(&g.ActorID, &g.SpaceID, &g.Role, &g.CreatedAt)
	return g, err
}

func (s *Store) revokeGrantTx(ctx context.Context, tx pgx.Tx, spaceID, actorID string) error {
	var role Role
	err := tx.QueryRow(ctx, `SELECT role FROM acd.grants WHERE space_id=$1 AND actor_id=$2 FOR UPDATE`,
		spaceID, actorID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if role == RoleOwner {
		if err = s.ensureAnotherOwner(ctx, tx, spaceID, actorID); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `DELETE FROM acd.grants WHERE space_id=$1 AND actor_id=$2`, spaceID, actorID)
	return err
}

// GrantRole creates or replaces a space grant. It is the administrative (CLI)
// entry point: the caller is trusted and no principal is checked, but every
// change is still serialized per space and cannot remove the last owner.
func (s *Store) GrantRole(ctx context.Context, spaceID, actorID string, role Role) error {
	if err := validateGrant(spaceID, actorID, role); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if err = lockSpace(ctx, tx, spaceID); err != nil {
		return err
	}
	if _, err = s.grantTx(ctx, tx, spaceID, actorID, role); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) RevokeGrant(ctx context.Context, spaceID, actorID string) error {
	if !validID(spaceID) || !validActorID(actorID) {
		return invalidf("space and actor are required")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if err = lockSpace(ctx, tx, spaceID); err != nil {
		return err
	}
	if err = s.revokeGrantTx(ctx, tx, spaceID, actorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// GrantAs creates or replaces a grant on behalf of an authenticated principal.
// Only a space owner may manage grants; reader/writer receives forbidden and a
// non-member or missing space is indistinguishable from not found.
func (s *Store) GrantAs(ctx context.Context, p Principal, spaceID, actorID string, role Role) (Grant, error) {
	if err := checkPrincipal(p); err != nil {
		return Grant{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Grant{}, err
	}
	defer tx.Rollback(context.Background())
	if err = s.requireOwner(ctx, tx, p, spaceID); err != nil {
		return Grant{}, err
	}
	if err = validateGrant(spaceID, actorID, role); err != nil {
		return Grant{}, err
	}
	if err = lockSpace(ctx, tx, spaceID); err != nil {
		return Grant{}, err
	}
	// Re-check after acquiring the lock so a concurrent revocation of the
	// caller cannot race between authorization and the write.
	if err = s.requireOwner(ctx, tx, p, spaceID); err != nil {
		return Grant{}, err
	}
	g, err := s.grantTx(ctx, tx, spaceID, actorID, role)
	if err != nil {
		return Grant{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Grant{}, err
	}
	return g, nil
}

// RevokeGrantAs removes a grant on behalf of an authenticated principal. The
// owner check, last-owner check and delete share one transaction and one space
// row lock.
func (s *Store) RevokeGrantAs(ctx context.Context, p Principal, spaceID, actorID string) error {
	if err := checkPrincipal(p); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if err = s.requireOwner(ctx, tx, p, spaceID); err != nil {
		return err
	}
	if !validID(spaceID) || !validActorID(actorID) {
		return invalidf("space and actor are required")
	}
	if err = lockSpace(ctx, tx, spaceID); err != nil {
		return err
	}
	if err = s.requireOwner(ctx, tx, p, spaceID); err != nil {
		return err
	}
	if err = s.revokeGrantTx(ctx, tx, spaceID, actorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListGrantsAs returns a space's grants to an owner only.
func (s *Store) ListGrantsAs(ctx context.Context, p Principal, spaceID string) ([]Grant, error) {
	if err := checkPrincipal(p); err != nil {
		return nil, err
	}
	if err := s.requireOwner(ctx, s.db, p, spaceID); err != nil {
		return nil, err
	}
	return s.listGrants(ctx, s.db, spaceID)
}

func (s *Store) ensureAnotherOwner(ctx context.Context, tx pgx.Tx, spaceID, except string) error {
	var owners int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM acd.grants
		WHERE space_id=$1 AND role='owner' AND actor_id<>$2`, spaceID, except).Scan(&owners); err != nil {
		return err
	}
	if owners == 0 {
		return conflictf(ErrPathConflict, "space must retain at least one owner")
	}
	return nil
}

func (s *Store) listGrants(ctx context.Context, q dbtx, spaceID string) ([]Grant, error) {
	rows, err := q.Query(ctx, `SELECT actor_id,space_id,role,created_at FROM acd.grants
		WHERE space_id=$1 ORDER BY actor_id`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Grant{}
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ActorID, &g.SpaceID, &g.Role, &g.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListGrants is the administrative (CLI) listing. It does not authenticate a
// principal; protocol callers must use ListGrantsAs.
func (s *Store) ListGrants(ctx context.Context, spaceID string) ([]Grant, error) {
	if !validID(spaceID) {
		return nil, invalidf("space is required")
	}
	return s.listGrants(ctx, s.db, spaceID)
}

func (s *Store) fixedFolderAllowed(ctx context.Context, q dbtx, spaceID, parentPath string) (bool, error) {
	var allowed bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.space_folders WHERE space_id=$1 AND path=$2)`,
		spaceID, parentPath).Scan(&allowed)
	return allowed, err
}

func (s *Store) Ready(ctx context.Context) error {
	if err := s.db.Ping(ctx); err != nil {
		return temporaryf("database unavailable")
	}
	version, err := SchemaVersion(ctx, s.db)
	if err != nil {
		return temporaryf("schema unavailable")
	}
	if version != migrations[len(migrations)-1].version {
		return temporaryf("schema is not current")
	}
	if err := s.blobs.Healthy(ctx); err != nil {
		return temporaryf("storage unavailable")
	}
	return nil
}

// normalizeTemplate canonicalizes fixed folders and completes parents. Root is
// writable only when explicitly listed.
type templateSet struct {
	Explicit    []string
	ExplicitSet map[string]bool
	Allowed     []string
}

func normalizeTemplate(paths []string) (templateSet, error) {
	if len(paths) == 0 || len(paths) > 1024 {
		return templateSet{}, invalidf("fixed spaces require 1 to 1024 folders")
	}
	explicitSet := map[string]bool{}
	for _, raw := range paths {
		p, err := NormalizePath(raw)
		if err != nil {
			return templateSet{}, err
		}
		explicitSet[p] = true
	}
	allowedSet := map[string]bool{}
	for p := range explicitSet {
		if p == "/" {
			allowedSet["/"] = true
			continue
		}
		cur := p
		for {
			allowedSet[cur] = true
			if cur == "/" || ParentPath(cur) == "/" {
				break
			}
			cur = ParentPath(cur)
		}
	}
	explicit := make([]string, 0, len(explicitSet))
	for p := range explicitSet {
		explicit = append(explicit, p)
	}
	sort.Strings(explicit)
	allowed := make([]string, 0, len(allowedSet))
	for p := range allowedSet {
		allowed = append(allowed, p)
	}
	slices.SortFunc(allowed, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	return templateSet{Explicit: explicit, ExplicitSet: explicitSet, Allowed: allowed}, nil
}

func decodeNullString(ns *string) string {
	if ns == nil {
		return ""
	}
	return *ns
}

func marshalResult(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func nowUTC() time.Time { return time.Now().UTC() }
