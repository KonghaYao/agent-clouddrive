package acdmigrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/index"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

type plannedVersion struct {
	OldID     string
	ID        string
	Hash      string
	Author    string
	Created   time.Time
	Seq       int64
	Head      bool
	MediaType string
	Size      int64
	Body      string
	Indexed   bool
}

type plannedFile struct {
	OldID       string
	ID          string
	Path        string
	Name        string
	Created     time.Time
	Updated     time.Time
	HeadID      string
	HeadSeq     int64
	IDPreserved bool
	OrderBasis  string
	Versions    []plannedVersion
}

type plannedArtifact struct {
	Source    sourceArtifact
	FileID    string
	VersionID string
	DirID     string
	Path      string
	Name      string
	MediaType string
	Size      int64
	Body      string
	Indexed   bool
}

type plannedShare struct {
	Source    sourceShare
	ID        string
	FileID    string
	VersionID string
	CreatedBy string
	CreatedAt time.Time
}

type plan struct {
	Fixed      *fixedPlan
	Working    *workingPlan
	Shares     []plannedShare
	Grants     []GrantMapping
	Warnings   []string
	SourceTime time.Time
}

type fixedPlan struct {
	SpaceID   string
	Name      string
	Folders   []string
	RootID    string
	FolderIDs map[string]string
	Files     []plannedFile
}

type workingPlan struct {
	SpaceID string
	Name    string
	RootID  string
	Items   []plannedArtifact
}

func buildPlan(ctx context.Context, pool *pgxpool.Pool, src *sourceSpace, actors map[string]map[string]core.Role, used map[string]bool) (*plan, []string) {
	p := &plan{}
	var errs []string
	var timestamps []time.Time
	for _, f := range src.Files {
		for _, v := range f.Versions {
			timestamps = append(timestamps, v.Created)
		}
	}
	for _, a := range src.Artifacts {
		timestamps = append(timestamps, a.Created)
	}
	if len(timestamps) == 0 {
		p.SourceTime = time.Now().UTC()
	} else {
		sort.Slice(timestamps, func(i, j int) bool { return timestamps[i].Before(timestamps[j]) })
		p.SourceTime = timestamps[0]
	}

	oldFileIDs := make([]string, 0, len(src.Files))
	oldVersionIDs := make([]string, 0)
	for _, f := range src.Files {
		oldFileIDs = append(oldFileIDs, f.ID)
		for _, v := range f.Versions {
			oldVersionIDs = append(oldVersionIDs, v.ID)
		}
	}
	existingEntries, err := existingIDs(ctx, pool, "entries", oldFileIDs)
	if err != nil {
		return p, []string{"check target file ids: " + err.Error()}
	}
	existingVersions, err := existingIDs(ctx, pool, "versions", oldVersionIDs)
	if err != nil {
		return p, []string{"check target version ids: " + err.Error()}
	}

	if src.HasLibrary {
		fixedID, _ := targetSpaceIDs(src.ID, false)
		fp := &fixedPlan{
			SpaceID:   fixedID,
			Name:      displayName(src.ID, ""),
			Folders:   append([]string{}, src.Folders...),
			RootID:    derivedID("root", src.ID, "fixed"),
			FolderIDs: map[string]string{"/": derivedID("root", src.ID, "fixed")},
		}
		sort.Slice(fp.Folders, func(i, j int) bool {
			li, lj := strings.Count(fp.Folders[i], "/"), strings.Count(fp.Folders[j], "/")
			if li != lj {
				return li < lj
			}
			return fp.Folders[i] < fp.Folders[j]
		})
		for _, folder := range fp.Folders {
			if folder == "/" {
				continue
			}
			fp.FolderIDs[folder] = reserveID("", derivedID("folder", src.ID, folder), used, existingEntries)
		}
		for _, f := range src.Files {
			name := core.BaseName(f.Path)
			fileID := reserveID(f.ID, derivedID("file", src.ID, f.ID), used, existingEntries)
			pf := plannedFile{OldID: f.ID, ID: fileID, Path: f.Path, Name: name, IDPreserved: fileID == f.ID && core.ValidID(f.ID)}
			pf.OrderBasis = "created,id ascending with source head last"
			var head sourceVersion
			var others []sourceVersion
			for _, v := range f.Versions {
				if v.ID == f.Head {
					head = v
				} else {
					others = append(others, v)
				}
			}
			if head.ID == "" {
				errs = append(errs, fmt.Sprintf("file %s head %s is missing", f.ID, f.Head))
				continue
			}
			sort.Slice(others, func(i, j int) bool {
				if others[i].Created.Equal(others[j].Created) {
					return others[i].ID < others[j].ID
				}
				return others[i].Created.Before(others[j].Created)
			})
			ordered := append(others, head)
			for i, v := range ordered {
				data := src.Blobs[v.Hash]
				body, indexed, mediaType := index.Extract(name, data)
				pv := plannedVersion{
					OldID: v.ID, ID: reserveID(v.ID, derivedID("version", src.ID, v.ID), used, existingVersions),
					Hash: v.Hash, Author: v.Author, Created: v.Created, Seq: int64(i + 1),
					Head: v.ID == f.Head, MediaType: mediaType, Size: int64(len(data)),
					Body: body, Indexed: indexed,
				}
				pf.Versions = append(pf.Versions, pv)
				if pv.Head {
					pf.HeadID, pf.HeadSeq = pv.ID, pv.Seq
				}
				if pf.Created.IsZero() || v.Created.Before(pf.Created) {
					pf.Created = v.Created
				}
			}
			pf.Updated = head.Created
			fp.Files = append(fp.Files, pf)
		}
		p.Fixed = fp
	}

	if len(src.Artifacts) > 0 {
		workingID, err := targetWorkingID(src.ID)
		if err != nil {
			return p, []string{err.Error()}
		}
		wp := &workingPlan{SpaceID: workingID, Name: displayName(src.ID, " working files"), RootID: derivedID("root", src.ID, "working")}
		artifactVersions := map[string]string{}
		for _, a := range src.Artifacts {
			data := src.Blobs[a.Hash]
			name := safeArtifactName(a.Name)
			component := safeComponent(a.ID)
			dirID := derivedID("artifact-dir", src.ID, a.ID)
			fileID := derivedID("working-file", src.ID, a.ID)
			versionID := derivedID("working-version", src.ID, a.ID)
			body, indexed, mediaType := index.Extract(name, data)
			item := plannedArtifact{
				Source: a, FileID: fileID, VersionID: versionID, DirID: dirID,
				Path: "/" + component + "/" + name, Name: name,
				MediaType: mediaType, Size: int64(len(data)), Body: body, Indexed: indexed,
			}
			wp.Items = append(wp.Items, item)
			artifactVersions[a.ID] = versionID
		}
		p.Working = wp

		for _, sh := range src.Shares {
			if !sh.Expires.After(time.Now()) {
				p.Warnings = append(p.Warnings, fmt.Sprintf("expired share %s… was not migrated", shortHash(sh.TokenHash)))
				continue
			}
			var artifact *plannedArtifact
			for i := range wp.Items {
				if wp.Items[i].Source.ID == sh.ArtifactID {
					artifact = &wp.Items[i]
					break
				}
			}
			if artifact == nil {
				errs = append(errs, fmt.Sprintf("share references missing artifact %s", sh.ArtifactID))
				continue
			}
			p.Shares = append(p.Shares, plannedShare{
				Source: sh, ID: derivedID("share", src.ID, sh.TokenHash),
				FileID: artifact.FileID, VersionID: artifact.VersionID,
				CreatedBy: artifact.Source.Author, CreatedAt: artifact.Source.Created,
			})
		}
	}

	for actor, role := range actors[src.ID] {
		if src.HasLibrary {
			p.Grants = append(p.Grants, GrantMapping{Space: "fixed", Actor: actor, Role: string(role)})
		}
		if p.Working != nil {
			p.Grants = append(p.Grants, GrantMapping{Space: "working", Actor: actor, Role: string(role)})
		}
	}
	sort.Slice(p.Grants, func(i, j int) bool {
		if p.Grants[i].Space != p.Grants[j].Space {
			return p.Grants[i].Space < p.Grants[j].Space
		}
		return p.Grants[i].Actor < p.Grants[j].Actor
	})
	if len(actors[src.ID]) > 0 {
		writers := 0
		for _, role := range actors[src.ID] {
			if role == core.RoleWriter {
				writers++
			}
		}
		if writers > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%d old writer(s) mapped to V2 writer; share management now requires owner", writers))
		}
	}
	for _, item := range p.Grants {
		_ = item
	}
	return p, errs
}

func targetWorkingID(space string) (string, error) {
	_, working := targetSpaceIDs(space, true)
	if working == "" {
		return "", errors.New("working space id is empty")
	}
	return working, nil
}

func reserveID(preferred, derived string, used, existing map[string]bool) string {
	if core.ValidID(preferred) && !used[preferred] && !existing[preferred] {
		used[preferred] = true
		return preferred
	}
	for i := 0; ; i++ {
		candidate := derived
		if i > 0 {
			candidate = derivedID(derived, fmt.Sprint(i))
		}
		if !used[candidate] && !existing[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}

func existingIDs(ctx context.Context, pool *pgxpool.Pool, table string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := pool.Query(ctx, `SELECT id FROM acd.`+table+` WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func completeState(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, space string) (fixed, working string, err error) {
	err = q.QueryRow(ctx, `SELECT detail->>'fixed_space',detail->>'working_space'
		FROM acd.migration_state WHERE source_key=$1 AND kind='complete'`, completeKey(space)).Scan(&fixed, &working)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return fixed, working, err
}

func dryRunSpace(ctx context.Context, pool *pgxpool.Pool, blobs core.Blobs, src *sourceSpace, actors map[string]map[string]core.Role, sr *SpaceReport) {
	used := map[string]bool{}
	p, errs := buildPlan(ctx, pool, src, actors, used)
	sr.Errors = append(sr.Errors, errs...)
	sr.Warnings = append(sr.Warnings, p.Warnings...)
	if p.Fixed != nil {
		sr.TargetFixed = p.Fixed.SpaceID
		sr.Files = append(sr.Files, fileMappings(p.Fixed)...)
		sr.Versions += len(p.Fixed.Files)
		for _, f := range p.Fixed.Files {
			sr.Versions += len(f.Versions)
		}
		sr.MappedFiles += len(p.Fixed.Files)
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.spaces WHERE id=$1)`, p.Fixed.SpaceID).Scan(&exists); err != nil {
			sr.Errors = append(sr.Errors, "check target space: "+err.Error())
		} else if exists {
			sr.Errors = append(sr.Errors, fmt.Sprintf("target space %s already exists without a migration record", p.Fixed.SpaceID))
		}
	}
	if p.Working != nil {
		sr.TargetWork = p.Working.SpaceID
		sr.Artifacts = artifactMappings(p.Working)
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.spaces WHERE id=$1)`, p.Working.SpaceID).Scan(&exists); err != nil {
			sr.Errors = append(sr.Errors, "check working space: "+err.Error())
		} else if exists {
			sr.Errors = append(sr.Errors, fmt.Sprintf("working space %s already exists without a migration record", p.Working.SpaceID))
		}
	}
	for _, sh := range p.Shares {
		sr.Shares = append(sr.Shares, ShareMapping{TargetID: sh.ID, ExpiresAt: sh.Source.Expires})
		sr.MappedShares++
	}
	sr.Grants = append(sr.Grants, p.Grants...)
	if fixed, working, err := completeState(ctx, pool, src.ID); err != nil {
		sr.Errors = append(sr.Errors, "read migration state: "+err.Error())
	} else if fixed != "" || working != "" {
		sr.Status = "skipped"
		sr.TargetFixed, sr.TargetWork = fixed, working
		sr.Warnings = append(sr.Warnings, "space was already migrated")
		sr.Errors = nil
	}
	if sr.Status != "skipped" && len(sr.Errors) > 0 {
		sr.Status = "failed"
	}
}

func fileMappings(fp *fixedPlan) []FileMapping {
	out := make([]FileMapping, 0, len(fp.Files))
	for _, f := range fp.Files {
		out = append(out, FileMapping{
			SourceID: f.OldID, TargetID: f.ID, Path: f.Path, Head: f.Versions[len(f.Versions)-1].OldID,
			TargetHead: f.HeadID, Versions: len(f.Versions), IDPreserved: f.IDPreserved,
			HeadSeq: f.HeadSeq, OrderingBasis: f.OrderBasis,
		})
	}
	return out
}

func artifactMappings(wp *workingPlan) []ArtifactMap {
	out := make([]ArtifactMap, 0, len(wp.Items))
	for _, item := range wp.Items {
		out = append(out, ArtifactMap{
			SourceID: item.Source.ID, TargetFile: item.FileID, TargetVer: item.VersionID,
			Path: item.Path, Hash: item.Source.Hash, Expires: item.Source.Expires,
		})
	}
	return out
}

func applySpace(ctx context.Context, pool *pgxpool.Pool, blobs core.Blobs, schema string, src *sourceSpace, actors map[string]map[string]core.Role, sr *SpaceReport) error {
	_ = schema
	fixedDone, workingDone, err := completeState(ctx, pool, src.ID)
	if err != nil {
		return err
	}
	if fixedDone != "" || workingDone != "" {
		sr.Status = "skipped"
		sr.TargetFixed, sr.TargetWork = fixedDone, workingDone
		sr.Warnings = append(sr.Warnings, "space was already migrated")
		return nil
	}
	used := map[string]bool{}
	p, planErrs := buildPlan(ctx, pool, src, actors, used)
	sr.Warnings = append(sr.Warnings, p.Warnings...)
	if len(planErrs) > 0 {
		return errors.New(strings.Join(planErrs, "; "))
	}
	if p.Fixed != nil {
		sr.TargetFixed = p.Fixed.SpaceID
	}
	if p.Working != nil {
		sr.TargetWork = p.Working.SpaceID
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if p.Fixed != nil {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:tree:"+p.Fixed.SpaceID); err != nil {
			return err
		}
	}
	if p.Working != nil {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:tree:"+p.Working.SpaceID); err != nil {
			return err
		}
	}
	if fixed, working, err := completeState(ctx, tx, src.ID); err != nil {
		return err
	} else if fixed != "" || working != "" {
		return tx.Rollback(ctx)
	}

	if err := pinAll(ctx, tx, blobs, src); err != nil {
		return err
	}
	if err := insertSpaces(ctx, tx, p, src, sr); err != nil {
		return err
	}
	if err := insertFixed(ctx, tx, p.Fixed); err != nil {
		return err
	}
	if err := insertWorking(ctx, tx, p.Working); err != nil {
		return err
	}
	if err := insertShares(ctx, tx, p, src, sr); err != nil {
		return err
	}
	if err := insertGrants(ctx, tx, p, src); err != nil {
		return err
	}
	if err := insertRequests(ctx, tx, p, src); err != nil {
		return err
	}
	if err := insertStates(ctx, tx, p, src); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	sr.Status = "applied"
	if p.Fixed != nil {
		sr.Files = fileMappings(p.Fixed)
	}
	if p.Working != nil {
		sr.Artifacts = artifactMappings(p.Working)
	}
	for _, sh := range p.Shares {
		sr.Shares = append(sr.Shares, ShareMapping{TargetID: sh.ID, ExpiresAt: sh.Source.Expires})
	}
	sr.Grants = append(sr.Grants, p.Grants...)
	sr.MappedFiles = len(sr.Files)
	sr.MappedShares = len(sr.Shares)
	if p.Fixed != nil {
		for _, f := range p.Fixed.Files {
			sr.Versions += len(f.Versions)
		}
	}
	return nil
}

func pinAll(ctx context.Context, tx pgx.Tx, blobs core.Blobs, src *sourceSpace) error {
	hashes := make([]string, 0, len(src.Blobs))
	for hash := range src.Blobs {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	for _, hash := range hashes {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:blob:"+hash); err != nil {
			return err
		}
		exists, err := blobs.Exists(ctx, hash)
		if err != nil {
			return fmt.Errorf("check blob %s: %w", hash, err)
		}
		if !exists {
			if _, err := blobs.Put(ctx, src.Blobs[hash]); err != nil {
				return fmt.Errorf("restore blob %s: %w", hash, err)
			}
		}
		created := src.timeForHash(hash)
		if _, err := tx.Exec(ctx, `INSERT INTO acd.blobs(hash,size,created_at,reclaim_state,reclaim_lease_until)
			VALUES($1,$2,$3,'live',NULL)
			ON CONFLICT(hash) DO UPDATE SET size=EXCLUDED.size,reclaim_state='live',
			reclaim_lease_until=NULL,updated_at=clock_timestamp()`, hash, len(src.Blobs[hash]), created); err != nil {
			return err
		}
	}
	return nil
}

func insertSpaces(ctx context.Context, tx pgx.Tx, p *plan, src *sourceSpace, sr *SpaceReport) error {
	if p.Fixed != nil {
		folders := p.Fixed.Folders
		if folders == nil {
			folders = []string{}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.spaces(id,name,mode,explicit_folders,created_at)
			VALUES($1,$2,'fixed',$3,$4)`, p.Fixed.SpaceID, p.Fixed.Name, folders, p.SourceTime); err != nil {
			return fmt.Errorf("insert fixed space: %w", err)
		}
	}
	if p.Working != nil {
		if _, err := tx.Exec(ctx, `INSERT INTO acd.spaces(id,name,mode,explicit_folders,created_at)
			VALUES($1,$2,'free','{}',$3)`, p.Working.SpaceID, p.Working.Name, p.SourceTime); err != nil {
			return fmt.Errorf("insert working space: %w", err)
		}
	}
	if p.Fixed != nil {
		if err := insertFolderEntries(ctx, tx, p.Fixed, p.SourceTime); err != nil {
			return err
		}
	}
	if p.Working != nil {
		if _, err := tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision,created_at)
			VALUES($1,$2,NULL,'folder','','/',1,$3)`, p.Working.RootID, p.Working.SpaceID, p.SourceTime); err != nil {
			return err
		}
	}
	return nil
}

func insertFolderEntries(ctx context.Context, tx pgx.Tx, fp *fixedPlan, created time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision,created_at)
		VALUES($1,$2,NULL,'folder','','/',1,$3)`, fp.RootID, fp.SpaceID, created); err != nil {
		return err
	}
	paths := make([]string, 0, len(fp.FolderIDs))
	for folder := range fp.FolderIDs {
		if folder != "/" {
			paths = append(paths, folder)
		}
	}
	sort.Slice(paths, func(i, j int) bool {
		li, lj := strings.Count(paths[i], "/"), strings.Count(paths[j], "/")
		if li != lj {
			return li < lj
		}
		return paths[i] < paths[j]
	})
	for _, folder := range paths {
		parent := core.ParentPath(folder)
		parentID, ok := fp.FolderIDs[parent]
		if !ok {
			return fmt.Errorf("folder %q has no parent entry", folder)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision,created_at)
			VALUES($1,$2,$3,'folder',$4,$5,1,$6)`, fp.FolderIDs[folder], fp.SpaceID, parentID,
			core.BaseName(folder), folder, created); err != nil {
			return err
		}
	}
	return nil
}

func insertFixed(ctx context.Context, tx pgx.Tx, fp *fixedPlan) error {
	if fp == nil {
		return nil
	}
	for _, f := range fp.Files {
		parentID := fp.FolderIDs[core.ParentPath(f.Path)]
		if parentID == "" {
			return fmt.Errorf("file %q has no parent entry", f.Path)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision,created_at)
			VALUES($1,$2,$3,'file',$4,$5,1,$6)`, f.ID, fp.SpaceID, parentID, f.Name, f.Path, f.Created); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.files(entry_id,space_id,metadata,head_version_id,content_type,created_at,updated_at)
			VALUES($1,$2,'{}'::jsonb,NULL,$3,$4,$5)`, f.ID, fp.SpaceID, f.Versions[len(f.Versions)-1].MediaType, f.Created, f.Updated); err != nil {
			return err
		}
		for _, v := range f.Versions {
			if _, err := tx.Exec(ctx, `INSERT INTO acd.versions(id,space_id,file_id,seq,blob_hash,size,media_type,author,created_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, v.ID, fp.SpaceID, f.ID, v.Seq, v.Hash, v.Size, v.MediaType, v.Author, v.Created); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE acd.files SET head_version_id=$1 WHERE space_id=$2 AND entry_id=$3`, f.HeadID, fp.SpaceID, f.ID); err != nil {
			return err
		}
		head := f.Versions[len(f.Versions)-1]
		if _, err := tx.Exec(ctx, `INSERT INTO acd.search_docs(space_id,file_id,version_id,name,path,body,indexed,media_type,metadata,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,'{}'::jsonb,$9)`, fp.SpaceID, f.ID, f.HeadID, f.Name, f.Path,
			head.Body, head.Indexed, head.MediaType, head.Created); err != nil {
			return err
		}
	}
	for _, folder := range fp.Folders {
		if _, err := tx.Exec(ctx, `INSERT INTO acd.space_folders(space_id,path,explicit)
			VALUES($1,$2,true)`, fp.SpaceID, folder); err != nil {
			return err
		}
	}
	return nil
}

func insertWorking(ctx context.Context, tx pgx.Tx, wp *workingPlan) error {
	if wp == nil {
		return nil
	}
	for _, item := range wp.Items {
		component := strings.TrimPrefix(core.ParentPath(item.Path), "/")
		if _, err := tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision,created_at)
			VALUES($1,$2,$3,'folder',$4,$5,1,$6)`, item.DirID, wp.SpaceID, wp.RootID,
			component, core.ParentPath(item.Path), item.Source.Created); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.entries(id,space_id,parent_id,kind,name,path,revision,created_at)
			VALUES($1,$2,$3,'file',$4,$5,1,$6)`, item.FileID, wp.SpaceID, item.DirID,
			item.Name, item.Path, item.Source.Created); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.files(entry_id,space_id,expires_at,metadata,head_version_id,content_type,created_at,updated_at)
			VALUES($1,$2,$3,'{}'::jsonb,NULL,$4,$5,$5)`, item.FileID, wp.SpaceID, item.Source.Expires,
			item.MediaType, item.Source.Created); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.versions(id,space_id,file_id,seq,blob_hash,size,media_type,author,created_at)
			VALUES($1,$2,$3,1,$4,$5,$6,$7,$8)`, item.VersionID, wp.SpaceID, item.FileID,
			item.Source.Hash, item.Size, item.MediaType, item.Source.Author, item.Source.Created); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE acd.files SET head_version_id=$1 WHERE space_id=$2 AND entry_id=$3`, item.VersionID, wp.SpaceID, item.FileID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.search_docs(space_id,file_id,version_id,name,path,body,indexed,media_type,metadata,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,'{}'::jsonb,$9)`, wp.SpaceID, item.FileID, item.VersionID,
			item.Name, item.Path, item.Body, item.Indexed, item.MediaType, item.Source.Created); err != nil {
			return err
		}
	}
	return nil
}

func insertShares(ctx context.Context, tx pgx.Tx, p *plan, src *sourceSpace, sr *SpaceReport) error {
	for _, sh := range p.Shares {
		if _, err := tx.Exec(ctx, `INSERT INTO acd.shares(id,space_id,file_id,version_id,token_hash,created_by,created_at,expires_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, sh.ID, p.Working.SpaceID, sh.FileID, sh.VersionID,
			sh.Source.TokenHash, sh.CreatedBy, sh.CreatedAt, sh.Source.Expires); err != nil {
			return fmt.Errorf("insert share: %w", err)
		}
	}
	return nil
}

func insertGrants(ctx context.Context, tx pgx.Tx, p *plan, src *sourceSpace) error {
	for _, grant := range p.Grants {
		target := ""
		switch grant.Space {
		case "fixed":
			if p.Fixed == nil {
				continue
			}
			target = p.Fixed.SpaceID
		case "working":
			if p.Working == nil {
				continue
			}
			target = p.Working.SpaceID
		}
		if _, err := tx.Exec(ctx, `INSERT INTO acd.grants(actor_id,space_id,role) VALUES($1,$2,$3)`,
			grant.Actor, target, grant.Role); err != nil {
			return fmt.Errorf("insert grant: %w", err)
		}
	}
	return nil
}

func insertRequests(ctx context.Context, tx pgx.Tx, p *plan, src *sourceSpace) error {
	if p.Fixed == nil {
		return nil
	}
	count := 0
	for _, f := range p.Fixed.Files {
		for _, v := range f.Versions {
			var source sourceVersion
			for _, candidate := range src.Files {
				if candidate.ID != f.OldID {
					continue
				}
				for _, item := range candidate.Versions {
					if item.ID == v.OldID {
						source = item
						break
					}
				}
			}
			if source.ID == "" {
				return fmt.Errorf("version %s disappeared while planning", v.OldID)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO acd.legacy_requests(source_space,author,request_id,fingerprint,target_space,target_file,target_version)
				VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`, src.ID, source.Author,
				source.RequestID, source.Fingerprint, p.Fixed.SpaceID, f.ID, v.ID); err != nil {
				return fmt.Errorf("export request key: %w", err)
			}
			count++
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO acd.migration_state(source_key,kind,source_space,target_space,target_id,detail)
		VALUES($1,'request_export',$2,$3,'',$4)`, requestsKey(src.ID), src.ID, p.Fixed.SpaceID,
		fmt.Sprintf(`{"count":%d}`, count))
	return err
}

func insertStates(ctx context.Context, tx pgx.Tx, p *plan, src *sourceSpace) error {
	detail := func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	}
	fixedID, workingID := "", ""
	if p.Fixed != nil {
		fixedID = p.Fixed.SpaceID
		if d, err := detail(map[string]any{"name": p.Fixed.Name, "folders": p.Fixed.Folders, "mode": "fixed"}); err != nil {
			return err
		} else if _, err := stateUpsert(ctx, tx, spaceKey(src.ID), "space", src.ID, fixedID, "", d); err != nil {
			return err
		}
		for _, f := range p.Fixed.Files {
			d, err := detail(map[string]any{
				"path": f.Path, "source_head": f.Versions[len(f.Versions)-1].OldID,
				"target_head": f.HeadID, "id_preserved": f.IDPreserved, "ordering_basis": f.OrderBasis,
			})
			if err != nil {
				return err
			}
			if _, err := stateUpsert(ctx, tx, fileKey(src.ID, f.OldID), "file", src.ID, fixedID, f.ID, d); err != nil {
				return err
			}
			for _, v := range f.Versions {
				d, err := detail(map[string]any{
					"hash": v.Hash, "author": v.Author, "created": v.Created,
					"seq": v.Seq, "head": v.Head, "target_file": f.ID,
				})
				if err != nil {
					return err
				}
				if _, err := stateUpsert(ctx, tx, versionKey(src.ID, v.OldID), "version", src.ID, fixedID, v.ID, d); err != nil {
					return err
				}
			}
		}
	}
	if p.Working != nil {
		workingID = p.Working.SpaceID
		if p.Fixed == nil {
			if d, err := detail(map[string]any{"name": p.Working.Name, "mode": "free"}); err != nil {
				return err
			} else if _, err := stateUpsert(ctx, tx, spaceKey(src.ID), "space", src.ID, workingID, "", d); err != nil {
				return err
			}
		}
		if d, err := detail(map[string]any{"name": p.Working.Name, "mode": "free"}); err != nil {
			return err
		} else if _, err := stateUpsert(ctx, tx, workingKey(src.ID), "working_space", src.ID, workingID, "", d); err != nil {
			return err
		}
		for _, item := range p.Working.Items {
			d, err := detail(map[string]any{
				"target_version": item.VersionID, "path": item.Path, "source_name": item.Source.Name,
				"hash": item.Source.Hash, "author": item.Source.Author, "created": item.Source.Created,
				"expires": item.Source.Expires, "session": item.Source.Session, "task": item.Source.Task,
			})
			if err != nil {
				return err
			}
			if _, err := stateUpsert(ctx, tx, artifactKey(src.ID, item.Source.ID), "artifact", src.ID, workingID, item.FileID, d); err != nil {
				return err
			}
		}
		for _, sh := range p.Shares {
			d, err := detail(map[string]any{"artifact": sh.Source.ArtifactID, "expires": sh.Source.Expires, "file": sh.FileID, "version": sh.VersionID})
			if err != nil {
				return err
			}
			if _, err := stateUpsert(ctx, tx, shareKey(src.ID, sh.Source.TokenHash), "share", src.ID, workingID, sh.ID, d); err != nil {
				return err
			}
		}
	}
	files, artifacts := 0, 0
	if p.Fixed != nil {
		files = len(p.Fixed.Files)
	}
	if p.Working != nil {
		artifacts = len(p.Working.Items)
	}
	d, err := detail(map[string]any{
		"fixed_space": fixedID, "working_space": workingID,
		"files": files, "versions": versionCount(p), "artifacts": artifacts,
		"shares": len(p.Shares), "completed_at": time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	target := fixedID
	if target == "" {
		target = workingID
	}
	_, err = stateUpsert(ctx, tx, completeKey(src.ID), "complete", src.ID, target, "done", d)
	return err
}

func versionCount(p *plan) int {
	n := 0
	if p.Fixed != nil {
		for _, f := range p.Fixed.Files {
			n += len(f.Versions)
		}
	}
	return n
}

func stateUpsert(ctx context.Context, tx pgx.Tx, key, kind, source, target, targetID string, detail any) (pgx.Row, error) {
	_, err := tx.Exec(ctx, `INSERT INTO acd.migration_state(source_key,kind,source_space,target_space,target_id,detail)
		VALUES($1,$2,$3,$4,$5,$6::jsonb)
		ON CONFLICT(source_key) DO UPDATE SET kind=EXCLUDED.kind,source_space=EXCLUDED.source_space,
		target_space=EXCLUDED.target_space,target_id=EXCLUDED.target_id,detail=EXCLUDED.detail,
		updated_at=clock_timestamp()`, key, kind, source, target, targetID, detail)
	return nil, err
}

func shortHash(hash string) string {
	if len(hash) <= 12 {
		return hash
	}
	return hash[:12]
}
