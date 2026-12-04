// Package acdmigrate converts the disposable acd_library prototype into the
// generic ACD V2 model. It is an offline, explicitly invoked tool: the service
// never migrates or clears prototype tables at startup.
//
// The package is the only place allowed to reference prototype names.
package acdmigrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"
)

const migrationLockKey = "acd:migrate-library"

var schemaPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Options controls one migration run. Dry-run is the default.
type Options struct {
	Apply        bool
	Verify       bool
	Resume       bool
	SourceSchema string
	ActorsFile   string
}

// Report is the machine-readable inventory, plan, mapping and verification
// result. It never contains plaintext tokens.
type Report struct {
	Mode          string        `json:"mode"`
	SourceSchema  string        `json:"source_schema"`
	SourcePresent bool          `json:"source_present"`
	GeneratedAt   time.Time     `json:"generated_at"`
	Inventory     Inventory     `json:"inventory"`
	Spaces        []SpaceReport `json:"spaces"`
	Warnings      []string      `json:"warnings,omitempty"`
	Errors        []string      `json:"errors,omitempty"`
}

type Inventory struct {
	Spaces           int `json:"spaces"`
	Libraries        int `json:"libraries"`
	Files            int `json:"files"`
	Versions         int `json:"versions"`
	Artifacts        int `json:"artifacts"`
	ExpiredArtifacts int `json:"expired_artifacts"`
	Shares           int `json:"shares"`
	LiveShares       int `json:"live_shares"`
	RequestKeys      int `json:"request_keys"`
	DistinctBlobs    int `json:"distinct_blobs"`
}

type SpaceReport struct {
	Source       string         `json:"source"`
	TargetFixed  string         `json:"target_fixed,omitempty"`
	TargetWork   string         `json:"target_working,omitempty"`
	Status       string         `json:"status"`
	Files        []FileMapping  `json:"files,omitempty"`
	Artifacts    []ArtifactMap  `json:"artifacts,omitempty"`
	Shares       []ShareMapping `json:"shares,omitempty"`
	Grants       []GrantMapping `json:"grants,omitempty"`
	Versions     int            `json:"versions"`
	MappedFiles  int            `json:"mapped_files"`
	MappedShares int            `json:"mapped_shares"`
	Warnings     []string       `json:"warnings,omitempty"`
	Errors       []string       `json:"errors,omitempty"`
}

type FileMapping struct {
	SourceID      string `json:"source_id"`
	TargetID      string `json:"target_id"`
	Path          string `json:"path"`
	Head          string `json:"head_version"`
	TargetHead    string `json:"target_head_version"`
	Versions      int    `json:"versions"`
	IDPreserved   bool   `json:"id_preserved"`
	HeadSeq       int64  `json:"head_seq"`
	OrderingBasis string `json:"ordering_basis,omitempty"`
}

type ArtifactMap struct {
	SourceID   string     `json:"source_id"`
	TargetFile string     `json:"target_file_id"`
	TargetVer  string     `json:"target_version_id"`
	Path       string     `json:"path"`
	Hash       string     `json:"hash"`
	Expires    *time.Time `json:"expires,omitempty"`
}

type ShareMapping struct {
	TargetID  string    `json:"target_id"`
	Artifact  string    `json:"source_artifact"`
	ExpiresAt time.Time `json:"expires_at"`
}

type GrantMapping struct {
	Space string `json:"space"`
	Actor string `json:"actor"`
	Role  string `json:"role"`
}

type sourceSpace struct {
	ID         string
	Folders    []string
	HasLibrary bool
	Files      []sourceFile
	Artifacts  []sourceArtifact
	Shares     []sourceShare
	Blobs      map[string][]byte
}

type sourceFile struct {
	ID, Path, Head string
	Versions       []sourceVersion
}

type sourceVersion struct {
	ID, Hash, Author, ArtifactID string
	RequestID, Fingerprint       string
	Created                      time.Time
}

type sourceArtifact struct {
	ID, Name, Hash, Author, Session, Task string
	Created                               time.Time
	Expires                               *time.Time
}

type sourceShare struct {
	TokenHash, ArtifactID string
	Expires               time.Time
}

// Run inventories and, when requested, applies or verifies the migration.
func Run(ctx context.Context, pool *pgxpool.Pool, blobs core.Blobs, opts Options) (Report, error) {
	schema := opts.SourceSchema
	if schema == "" {
		schema = "acd_library"
	}
	if !schemaPattern.MatchString(schema) {
		return Report{}, fmt.Errorf("invalid source schema %q", opts.SourceSchema)
	}
	if opts.Apply && opts.Verify {
		return Report{}, errors.New("apply and verify are mutually exclusive")
	}
	if opts.Resume {
		opts.Apply = true
	}
	mode := "dry-run"
	if opts.Verify {
		mode = "verify"
	} else if opts.Apply {
		mode = "apply"
	}
	report := Report{
		Mode:         mode,
		SourceSchema: schema,
		GeneratedAt:  time.Now().UTC(),
		Spaces:       []SpaceReport{},
	}
	if err := core.Migrate(ctx, pool); err != nil {
		return report, fmt.Errorf("apply ACD schema: %w", err)
	}
	// Serialize migration runs, including across processes.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return report, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1,0))`, migrationLockKey); err != nil {
		return report, err
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, migrationLockKey)
	}()

	present, err := sourcePresent(ctx, pool, schema)
	if err != nil {
		return report, err
	}
	report.SourcePresent = present
	if !present {
		report.Warnings = append(report.Warnings, "source schema or tables not found; nothing to migrate")
		if opts.Verify {
			return report, errors.New("source schema not found; cannot verify")
		}
		return report, nil
	}
	inv, spaces, err := inventory(ctx, pool, schema)
	if err != nil {
		return report, err
	}
	report.Inventory = inv
	actors, actorWarnings := loadActors(opts.ActorsFile)
	report.Warnings = append(report.Warnings, actorWarnings...)
	if len(actors) == 0 && opts.ActorsFile == "" {
		report.Warnings = append(report.Warnings, "no --actors-file supplied; grants were not migrated")
	}

	if opts.Apply {
		// Validate every source space and every blob before the first write.
		// A single corrupt source therefore blocks the whole switch instead of
		// leaving earlier spaces migrated.
		for _, oldSpace := range spaces {
			_, errs := loadSpace(ctx, pool, blobs, schema, oldSpace)
			if len(errs) > 0 {
				report.Errors = append(report.Errors, prefixErrors(oldSpace, errs)...)
			}
		}
		if len(report.Errors) > 0 {
			return report, fmt.Errorf("%d source problems block the migration", len(report.Errors))
		}
	}

	for _, oldSpace := range spaces {
		src, srcErrs := loadSpace(ctx, pool, blobs, schema, oldSpace)
		sr := SpaceReport{Source: oldSpace, Status: "planned"}
		sr.Errors = append(sr.Errors, srcErrs...)
		if len(srcErrs) == 0 {
			if src.HasLibrary {
				sr.TargetFixed, _ = targetSpaceIDs(oldSpace, false)
			}
			if len(src.Artifacts) > 0 {
				_, sr.TargetWork = targetSpaceIDs(oldSpace, true)
			}
		}
		if len(srcErrs) > 0 {
			sr.Status = "failed"
			report.Errors = append(report.Errors, prefixErrors(oldSpace, srcErrs)...)
			report.Spaces = append(report.Spaces, sr)
			if opts.Apply {
				return report, fmt.Errorf("space %q has source errors", oldSpace)
			}
			continue
		}
		switch {
		case opts.Verify:
			verifySpace(ctx, pool, blobs, schema, src, actors, &sr)
		case opts.Apply:
			if err := applySpace(ctx, pool, blobs, schema, src, actors, &sr); err != nil {
				sr.Status = "failed"
				sr.Errors = append(sr.Errors, err.Error())
				report.Errors = append(report.Errors, oldSpace+": "+err.Error())
				report.Spaces = append(report.Spaces, sr)
				return report, fmt.Errorf("space %q: %w", oldSpace, err)
			}
		default:
			dryRunSpace(ctx, pool, blobs, src, actors, &sr)
		}
		if sr.Status == "failed" {
			report.Errors = append(report.Errors, prefixErrors(oldSpace, sr.Errors)...)
		}
		report.Spaces = append(report.Spaces, sr)
	}
	if opts.Verify {
		for _, sr := range report.Spaces {
			report.Errors = append(report.Errors, prefixErrors(sr.Source, sr.Errors)...)
		}
	}
	if len(report.Errors) > 0 {
		return report, fmt.Errorf("%d migration problems", len(report.Errors))
	}
	return report, nil
}

func prefixErrors(space string, errs []string) []string {
	out := make([]string, 0, len(errs))
	for _, item := range errs {
		out = append(out, space+": "+item)
	}
	return out
}

func sourcePresent(ctx context.Context, pool *pgxpool.Pool, schema string) (bool, error) {
	var present bool
	err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+".libraries").Scan(&present)
	return present, err
}

func inventory(ctx context.Context, pool *pgxpool.Pool, schema string) (Inventory, []string, error) {
	q := func(table string) string { return pgx.Identifier{schema, table}.Sanitize() }
	var inv Inventory
	spaces := map[string]bool{}
	rows, err := pool.Query(ctx, `SELECT space FROM `+q("libraries")+`
		UNION SELECT space FROM `+q("files")+`
		UNION SELECT space FROM `+q("artifacts")+`
		UNION SELECT space FROM `+q("versions")+`
		ORDER BY 1`)
	if err != nil {
		return inv, nil, err
	}
	for rows.Next() {
		var space string
		if err := rows.Scan(&space); err != nil {
			rows.Close()
			return inv, nil, err
		}
		spaces[space] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return inv, nil, err
	}
	rows.Close()
	list := make([]string, 0, len(spaces))
	for space := range spaces {
		list = append(list, space)
	}
	sort.Strings(list)
	inv.Spaces = len(list)

	counts := []struct {
		query string
		dst   *int
	}{
		{`SELECT count(*) FROM ` + q("libraries"), &inv.Libraries},
		{`SELECT count(*) FROM ` + q("files"), &inv.Files},
		{`SELECT count(*) FROM ` + q("versions"), &inv.Versions},
		{`SELECT count(*) FROM ` + q("artifacts"), &inv.Artifacts},
		{`SELECT count(*) FROM ` + q("artifacts") + ` WHERE expires IS NOT NULL AND expires <= clock_timestamp()`, &inv.ExpiredArtifacts},
		{`SELECT count(*) FROM ` + q("shares"), &inv.Shares},
		{`SELECT count(*) FROM ` + q("shares") + ` WHERE expires > clock_timestamp()`, &inv.LiveShares},
		{`SELECT count(*) FROM ` + q("versions"), &inv.RequestKeys},
		{`SELECT count(*) FROM (SELECT hash FROM ` + q("versions") + ` UNION SELECT hash FROM ` + q("artifacts") + `) h`, &inv.DistinctBlobs},
	}
	for _, item := range counts {
		if err := pool.QueryRow(ctx, item.query).Scan(item.dst); err != nil {
			return inv, nil, err
		}
	}
	return inv, list, nil
}

func loadSpace(ctx context.Context, pool *pgxpool.Pool, blobs core.Blobs, schema, space string) (*sourceSpace, []string) {
	q := func(table string) string { return pgx.Identifier{schema, table}.Sanitize() }
	out := &sourceSpace{ID: space, Blobs: map[string][]byte{}}
	var errs []string
	err := pool.QueryRow(ctx, `SELECT folders FROM `+q("libraries")+` WHERE space=$1`, space).Scan(&out.Folders)
	switch {
	case err == nil:
		out.HasLibrary = true
		if len(out.Folders) == 0 {
			errs = append(errs, "library has an empty folder template")
		}
	case errors.Is(err, pgx.ErrNoRows):
		out.HasLibrary = false
	default:
		errs = append(errs, "read library: "+err.Error())
	}

	rows, err := pool.Query(ctx, `SELECT id,path,head FROM `+q("files")+` WHERE space=$1 ORDER BY path`, space)
	if err != nil {
		return out, append(errs, "read files: "+err.Error())
	}
	for rows.Next() {
		var f sourceFile
		if err := rows.Scan(&f.ID, &f.Path, &f.Head); err != nil {
			rows.Close()
			return out, append(errs, "scan file: "+err.Error())
		}
		out.Files = append(out.Files, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		errs = append(errs, "read files: "+err.Error())
	}
	if !out.HasLibrary && len(out.Files) > 0 {
		errs = append(errs, "files exist without a library row")
	}

	rows, err = pool.Query(ctx, `SELECT id,file_id,hash,author,artifact_id,created,request_id,fingerprint
		FROM `+q("versions")+` WHERE space=$1 ORDER BY file_id,created,id`, space)
	if err != nil {
		return out, append(errs, "read versions: "+err.Error())
	}
	byFile := map[string][]sourceVersion{}
	for rows.Next() {
		var v sourceVersion
		var fileID string
		if err := rows.Scan(&v.ID, &fileID, &v.Hash, &v.Author, &v.ArtifactID, &v.Created, &v.RequestID, &v.Fingerprint); err != nil {
			rows.Close()
			return out, append(errs, "scan version: "+err.Error())
		}
		byFile[fileID] = append(byFile[fileID], v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		errs = append(errs, "read versions: "+err.Error())
	}
	for i := range out.Files {
		out.Files[i].Versions = byFile[out.Files[i].ID]
		if len(out.Files[i].Versions) == 0 {
			errs = append(errs, fmt.Sprintf("file %s has no versions", out.Files[i].ID))
			continue
		}
		found := false
		for _, v := range out.Files[i].Versions {
			if v.ID == out.Files[i].Head {
				found = true
				break
			}
		}
		if !found {
			errs = append(errs, fmt.Sprintf("file %s head %s is not among its versions", out.Files[i].ID, out.Files[i].Head))
		}
	}

	rows, err = pool.Query(ctx, `SELECT id,name,hash,author,session_id,task_id,created,expires
		FROM `+q("artifacts")+` WHERE space=$1 ORDER BY created,id`, space)
	if err != nil {
		return out, append(errs, "read artifacts: "+err.Error())
	}
	for rows.Next() {
		var a sourceArtifact
		if err := rows.Scan(&a.ID, &a.Name, &a.Hash, &a.Author, &a.Session, &a.Task, &a.Created, &a.Expires); err != nil {
			rows.Close()
			return out, append(errs, "scan artifact: "+err.Error())
		}
		out.Artifacts = append(out.Artifacts, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		errs = append(errs, "read artifacts: "+err.Error())
	}

	rows, err = pool.Query(ctx, `SELECT token_hash,artifact_id,expires FROM `+q("shares")+` WHERE space=$1 ORDER BY expires,token_hash`, space)
	if err != nil {
		return out, append(errs, "read shares: "+err.Error())
	}
	for rows.Next() {
		var sh sourceShare
		if err := rows.Scan(&sh.TokenHash, &sh.ArtifactID, &sh.Expires); err != nil {
			rows.Close()
			return out, append(errs, "scan share: "+err.Error())
		}
		out.Shares = append(out.Shares, sh)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		errs = append(errs, "read shares: "+err.Error())
	}

	artifactByID := map[string]sourceArtifact{}
	for _, a := range out.Artifacts {
		artifactByID[a.ID] = a
	}
	hashes := map[string]bool{}
	for _, f := range out.Files {
		for _, v := range f.Versions {
			if v.ArtifactID != "" {
				artifact, ok := artifactByID[v.ArtifactID]
				if !ok {
					errs = append(errs, fmt.Sprintf("version %s references missing artifact %s", v.ID, v.ArtifactID))
				} else if artifact.Hash != v.Hash {
					errs = append(errs, fmt.Sprintf("version %s hash does not match artifact %s", v.ID, v.ArtifactID))
				}
			}
			hashes[v.Hash] = true
		}
	}
	for _, a := range out.Artifacts {
		hashes[a.Hash] = true
	}
	for hash := range hashes {
		data, err := blobs.Get(ctx, hash)
		if err != nil {
			errs = append(errs, fmt.Sprintf("blob %s is unavailable or corrupt", hash))
			continue
		}
		if int64(len(data)) > core.MaxBytes {
			errs = append(errs, fmt.Sprintf("blob %s exceeds %d bytes", hash, core.MaxBytes))
			continue
		}
		out.Blobs[hash] = data
	}

	// Validate paths and templates before any target write.
	if out.HasLibrary {
		normalized := map[string]bool{}
		for _, folder := range out.Folders {
			clean, err := core.NormalizePath(folder)
			if err != nil || clean != folder {
				errs = append(errs, fmt.Sprintf("folder %q is not a canonical V2 path", folder))
				continue
			}
			normalized[folder] = true
		}
		for _, f := range out.Files {
			clean, err := core.NormalizePath(f.Path)
			if err != nil || clean != f.Path {
				errs = append(errs, fmt.Sprintf("file path %q is not canonical: %v", f.Path, err))
				continue
			}
			parent := core.ParentPath(f.Path)
			if !normalized[parent] {
				errs = append(errs, fmt.Sprintf("file %s parent %q is outside the folder template", f.ID, parent))
			}
		}
	}
	return out, errs
}

func (s *sourceSpace) timeForHash(hash string) time.Time {
	var found time.Time
	for _, f := range s.Files {
		for _, v := range f.Versions {
			if v.Hash == hash && (found.IsZero() || v.Created.Before(found)) {
				found = v.Created
			}
		}
	}
	for _, a := range s.Artifacts {
		if a.Hash == hash && (found.IsZero() || a.Created.Before(found)) {
			found = a.Created
		}
	}
	if found.IsZero() {
		return time.Now().UTC()
	}
	return found
}

func targetSpaceIDs(space string, withWorking bool) (string, string) {
	fixed := derivedID("space", space)
	if !withWorking {
		return fixed, ""
	}
	return fixed, derivedID("working-space", space)
}

func derivedID(parts ...string) string {
	h := sha256.New()
	h.Write([]byte("acd-migrate"))
	for _, part := range parts {
		h.Write([]byte{0})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func displayName(space, suffix string) string {
	name := space + suffix
	if name == "" {
		name = "space" + suffix
	}
	if len(name) <= 256 {
		return name
	}
	runes := []rune(name)
	for len(string(runes)) > 256 {
		runes = runes[:len(runes)-1]
	}
	return string(runes)
}

func safeArtifactName(raw string) string {
	name := norm.NFC.String(raw)
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "content"
	}
	runes := []rune(name)
	for len(string(runes)) > 255 {
		runes = runes[:len(runes)-1]
	}
	return string(runes)
}

func safeComponent(id string) string {
	if id != "" && len(id) <= 255 && utf8.ValidString(id) && strings.TrimSpace(id) == id &&
		id != "." && id != ".." && !strings.ContainsAny(id, "/\\") &&
		strings.IndexFunc(id, unicode.IsControl) == -1 {
		return id
	}
	return derivedID("artifact-dir", id)
}

type oldActor struct {
	Token string `json:"token"`
	Space string `json:"space"`
	ID    string `json:"id"`
	Write bool   `json:"write"`
}

func loadActors(path string) (map[string]map[string]core.Role, []string) {
	out := map[string]map[string]core.Role{}
	if path == "" {
		return out, nil
	}
	var warnings []string
	raw, err := readFile(path)
	if err != nil {
		return out, []string{"cannot read actors file: " + err.Error()}
	}
	var rows []oldActor
	if err := json.Unmarshal(raw, &rows); err != nil {
		return out, []string{"actors file is not a JSON array: " + err.Error()}
	}
	type key struct{ space, actor string }
	seen := map[key]core.Role{}
	for _, row := range rows {
		if row.Space == "" || row.ID == "" {
			warnings = append(warnings, "actors file contains an entry without space or id")
			continue
		}
		if !core.ValidActorID(row.ID) {
			warnings = append(warnings, fmt.Sprintf("actor id %q is not valid for V2", row.ID))
			continue
		}
		role := core.RoleReader
		if row.Write {
			role = core.RoleWriter
		}
		k := key{row.Space, row.ID}
		if previous, ok := seen[k]; ok && previous != role {
			warnings = append(warnings, fmt.Sprintf("actor %q has conflicting roles in space %q", row.ID, row.Space))
			role = core.RoleWriter
		}
		seen[k] = role
		if out[row.Space] == nil {
			out[row.Space] = map[string]core.Role{}
		}
		out[row.Space][row.ID] = role
	}
	return out, warnings
}

func verifySpace(ctx context.Context, pool *pgxpool.Pool, blobs core.Blobs, schema string, src *sourceSpace, actors map[string]map[string]core.Role, sr *SpaceReport) {
	_ = schema
	sr.Status = "verified"
	addErr := func(format string, args ...any) {
		sr.Errors = append(sr.Errors, fmt.Sprintf(format, args...))
	}
	fixedID, workingID := "", ""
	if src.HasLibrary {
		fixedID, _ = targetSpaceIDs(src.ID, false)
	}
	if len(src.Artifacts) > 0 {
		_, workingID = targetSpaceIDs(src.ID, true)
	}
	sr.TargetFixed, sr.TargetWork = fixedID, workingID
	if src.HasLibrary {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.spaces WHERE id=$1)`, fixedID).Scan(&exists); err != nil || !exists {
			addErr("fixed space %s is missing", fixedID)
		}
	}
	if workingID != "" {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.spaces WHERE id=$1)`, workingID).Scan(&exists); err != nil || !exists {
			addErr("working space %s is missing", workingID)
		}
	}

	for _, f := range src.Files {
		var targetID, targetHead string
		err := pool.QueryRow(ctx, `SELECT target_id,detail->>'target_head' FROM acd.migration_state
			WHERE source_key=$1 AND kind='file'`, fileKey(src.ID, f.ID)).Scan(&targetID, &targetHead)
		if err != nil {
			addErr("file %s is not mapped", f.ID)
			continue
		}
		var path, head, spaceID string
		if err := pool.QueryRow(ctx, `SELECT e.path,f.head_version_id,e.space_id FROM acd.entries e
			JOIN acd.files f ON f.space_id=e.space_id AND f.entry_id=e.id
			WHERE e.id=$1 AND e.kind='file'`, targetID).Scan(&path, &head, &spaceID); err != nil {
			addErr("target file %s is missing", targetID)
			continue
		}
		if path != f.Path || spaceID != fixedID {
			addErr("target file %s has path %q in space %s", targetID, path, spaceID)
		}
		if head != targetHead {
			addErr("target file %s head %s does not match mapping %s", targetID, head, targetHead)
		}
		var maxSeq int64
		if err := pool.QueryRow(ctx, `SELECT max(seq) FROM acd.versions WHERE space_id=$1 AND file_id=$2`, fixedID, targetID).Scan(&maxSeq); err != nil {
			addErr("target file %s has no versions", targetID)
		} else {
			var headSeq int64
			if err := pool.QueryRow(ctx, `SELECT seq FROM acd.versions WHERE id=$1`, head).Scan(&headSeq); err != nil || headSeq != maxSeq {
				addErr("target file %s head is not the newest sequence", targetID)
			}
			var docVersion string
			if err := pool.QueryRow(ctx, `SELECT version_id FROM acd.search_docs WHERE space_id=$1 AND file_id=$2`, fixedID, targetID).Scan(&docVersion); err != nil || docVersion != head {
				addErr("target file %s search document does not match the head", targetID)
			}
		}
		for _, v := range f.Versions {
			var mapped, mappedFile string
			var expectedSeq int64
			err := pool.QueryRow(ctx, `SELECT target_id,detail->>'target_file',(detail->>'seq')::bigint
				FROM acd.migration_state WHERE source_key=$1 AND kind='version'`, versionKey(src.ID, v.ID)).
				Scan(&mapped, &mappedFile, &expectedSeq)
			if err != nil {
				addErr("version %s is not mapped", v.ID)
				continue
			}
			if mappedFile != targetID {
				addErr("version %s mapping points at file %s, want %s", v.ID, mappedFile, targetID)
			}
			var targetHash, targetAuthor string
			var targetCreated time.Time
			var size, targetSeq int64
			if err := pool.QueryRow(ctx, `SELECT blob_hash,author,created_at,size,seq FROM acd.versions WHERE id=$1`, mapped).
				Scan(&targetHash, &targetAuthor, &targetCreated, &size, &targetSeq); err != nil {
				addErr("target version %s is missing", mapped)
				continue
			}
			if targetHash != v.Hash || targetAuthor != v.Author || !targetCreated.Equal(v.Created) {
				addErr("target version %s metadata does not match source %s", mapped, v.ID)
			}
			var exported int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM acd.legacy_requests
				WHERE source_space=$1 AND author=$2 AND request_id=$3 AND target_version=$4`,
				src.ID, v.Author, v.RequestID, mapped).Scan(&exported); err != nil || exported != 1 {
				addErr("request key for version %s was not exported", v.ID)
			}
			data, err := blobs.Get(ctx, targetHash)
			if err != nil || int64(len(data)) != size {
				addErr("target version %s content is unavailable or truncated", mapped)
			}
			if targetSeq != expectedSeq {
				addErr("target version %s seq %d does not match mapping %d", mapped, targetSeq, expectedSeq)
			}
		}
	}

	for _, a := range src.Artifacts {
		var targetFile, targetVer, hash string
		err := pool.QueryRow(ctx, `SELECT target_id,detail->>'target_version',detail->>'hash' FROM acd.migration_state
			WHERE source_key=$1 AND kind='artifact'`, artifactKey(src.ID, a.ID)).Scan(&targetFile, &targetVer, &hash)
		if err != nil {
			addErr("artifact %s is not mapped", a.ID)
			continue
		}
		var expires *time.Time
		var targetHash string
		if err := pool.QueryRow(ctx, `SELECT f.expires_at,v.blob_hash FROM acd.files f
			JOIN acd.versions v ON v.space_id=f.space_id AND v.file_id=f.entry_id AND v.id=f.head_version_id
			WHERE f.entry_id=$1 AND f.space_id=$2`, targetFile, workingID).Scan(&expires, &targetHash); err != nil {
			addErr("working file %s is missing", targetFile)
			continue
		}
		if hash != a.Hash || targetHash != a.Hash {
			addErr("artifact %s hash mismatch", a.ID)
		}
		if (expires == nil) != (a.Expires == nil) || (expires != nil && !expires.Equal(*a.Expires)) {
			addErr("artifact %s expiry mismatch", a.ID)
		}
	}

	for _, sh := range src.Shares {
		var targetID string
		err := pool.QueryRow(ctx, `SELECT target_id FROM acd.migration_state WHERE source_key=$1 AND kind='share'`,
			shareKey(src.ID, sh.TokenHash)).Scan(&targetID)
		if sh.Expires.After(time.Now()) {
			if err != nil {
				addErr("live share %s is not mapped", sh.TokenHash[:12])
				continue
			}
			var expires time.Time
			var shareFile, shareVersion string
			if err := pool.QueryRow(ctx, `SELECT expires_at,file_id,version_id FROM acd.shares WHERE id=$1`, targetID).
				Scan(&expires, &shareFile, &shareVersion); err != nil || !expires.Equal(sh.Expires) {
				addErr("share %s expiry mismatch", targetID)
			} else {
				var artifactFile, artifactVersion string
				if err := pool.QueryRow(ctx, `SELECT target_id,detail->>'target_version' FROM acd.migration_state
					WHERE source_key=$1 AND kind='artifact'`, artifactKey(src.ID, sh.ArtifactID)).
					Scan(&artifactFile, &artifactVersion); err != nil || shareFile != artifactFile || shareVersion != artifactVersion {
					addErr("share %s is not pinned to the migrated artifact version", targetID)
				}
			}
		} else if err == nil {
			addErr("expired share %s was revived", targetID)
		}
	}

	for actor, role := range actors[src.ID] {
		for _, target := range []string{fixedID, workingID} {
			if target == "" {
				continue
			}
			var actual core.Role
			err := pool.QueryRow(ctx, `SELECT role FROM acd.grants WHERE actor_id=$1 AND space_id=$2`, actor, target).Scan(&actual)
			if err != nil || actual != role {
				addErr("grant %s=%s in space %s is missing", actor, role, target)
			}
		}
	}
	if len(sr.Errors) > 0 {
		sr.Status = "failed"
	}
}

func fileKey(space, id string) string          { return "file:" + space + ":" + id }
func versionKey(space, id string) string       { return "version:" + space + ":" + id }
func artifactKey(space, id string) string      { return "artifact:" + space + ":" + id }
func shareKey(space, hash string) string       { return "share:" + space + ":" + hash }
func spaceKey(space string) string             { return "space:" + space }
func workingKey(space string) string           { return "working-space:" + space }
func completeKey(space string) string          { return "migration:" + space }
func requestsKey(space string) string          { return "requests:" + space }
func fileIDKey(kind, space, old string) string { return kind + ":" + space + ":" + old }
