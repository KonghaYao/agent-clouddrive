package core

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/jackc/pgx/v5"
)

// migrationGuardKey is shared with the offline migration tool. Real GC refuses
// to run while a migration holds the session-level advisory lock.
const migrationGuardKey = "acd:migrate-library"

type blobLister interface {
	List(context.Context) ([]blob.Info, error)
}

type GCInput struct {
	DryRun bool
	Grace  time.Duration
	Limit  int
}

// GC removes blobs that are older than the grace period and have no version
// reference. A persistent claim and a per-digest advisory lock coordinate with
// concurrent writers and other collectors. Dry-run performs only reads.
func (s *Store) GC(ctx context.Context, in GCInput) (GCReport, error) {
	if in.Grace < 0 {
		return GCReport{}, invalidf("grace must not be negative")
	}
	if in.Limit == 0 {
		in.Limit = 1000
	}
	if in.Limit < 1 || in.Limit > 10000 {
		return GCReport{}, invalidf("limit must be between 1 and 10000")
	}
	report := GCReport{DryRun: in.DryRun, Grace: in.Grace.String(), Candidates: []GCItem{}}
	if !in.DryRun {
		var locked bool
		if err := s.db.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, migrationGuardKey).Scan(&locked); err != nil {
			return report, err
		}
		if !locked {
			return report, temporaryf("a data migration is in progress; retry later")
		}
	}
	var listed []blob.Info
	if lister, ok := s.blobs.(blobLister); ok {
		var err error
		listed, err = lister.List(ctx)
		if err != nil {
			return report, fmt.Errorf("list blob directory: %w", err)
		}
	}
	adopted := map[string]bool{}
	if !in.DryRun && len(listed) > 0 {
		var err error
		adopted, err = s.adoptOrphans(ctx, listed)
		if err != nil {
			return report, fmt.Errorf("register orphan blobs: %w", err)
		}
		report.Adopted = len(adopted)
	}
	rows, err := s.db.Query(ctx, `SELECT b.hash,b.size,b.created_at
		FROM acd.blobs b
		WHERE b.created_at <= clock_timestamp() - make_interval(secs => $1::double precision)
		AND ((b.reclaim_state='live'
			AND NOT EXISTS (SELECT 1 FROM acd.versions v WHERE v.blob_hash=b.hash))
			OR (b.reclaim_state='claimed'
			AND (b.reclaim_lease_until IS NULL OR b.reclaim_lease_until < clock_timestamp())))
		ORDER BY b.created_at,b.hash LIMIT $2`, in.Grace.Seconds(), in.Limit)
	if err != nil {
		return GCReport{}, err
	}
	for rows.Next() {
		var item GCItem
		if err := rows.Scan(&item.Hash, &item.Size, &item.CreatedAt); err != nil {
			rows.Close()
			return GCReport{}, err
		}
		item.Origin = "registry"
		if adopted[item.Hash] {
			item.Origin = "filesystem"
		}
		report.Candidates = append(report.Candidates, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return GCReport{}, err
	}
	rows.Close()
	if in.DryRun {
		known, err := s.knownBlobHashes(ctx, listed)
		if err != nil {
			return GCReport{}, err
		}
		cutoff := time.Now().Add(-in.Grace)
		seen := make(map[string]bool, len(report.Candidates))
		for _, item := range report.Candidates {
			seen[item.Hash] = true
		}
		for _, info := range listed {
			if known[info.Hash] || seen[info.Hash] || info.Modified.After(cutoff) {
				continue
			}
			report.Candidates = append(report.Candidates, GCItem{
				Hash: info.Hash, Size: info.Size, CreatedAt: info.Modified, Origin: "filesystem",
			})
		}
		sort.Slice(report.Candidates, func(i, j int) bool {
			if report.Candidates[i].CreatedAt.Equal(report.Candidates[j].CreatedAt) {
				return report.Candidates[i].Hash < report.Candidates[j].Hash
			}
			return report.Candidates[i].CreatedAt.Before(report.Candidates[j].CreatedAt)
		})
		if len(report.Candidates) > in.Limit {
			report.Candidates = report.Candidates[:in.Limit]
		}
		return report, nil
	}
	for _, item := range report.Candidates {
		deleted, err := s.reclaimOne(ctx, item, in.Grace)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %s", item.Hash, Message(err)))
			continue
		}
		if deleted {
			report.Deleted++
			report.Reclaimed += item.Size
		} else {
			report.Skipped++
		}
	}
	if cleaner, ok := s.blobs.(interface {
		CleanTemp(context.Context, time.Time) (int, error)
	}); ok {
		// Never delete a temp file that could belong to an in-flight upload,
		// even when the caller asked for a zero grace period.
		cutoff := time.Now().Add(-in.Grace)
		if minimum := time.Now().Add(-10 * time.Minute); cutoff.After(minimum) {
			cutoff = minimum
		}
		if _, err := cleaner.CleanTemp(ctx, cutoff); err != nil {
			report.Errors = append(report.Errors, "temp cleanup: "+Message(err))
		}
	}
	return report, nil
}

func (s *Store) knownBlobHashes(ctx context.Context, listed []blob.Info) (map[string]bool, error) {
	out := make(map[string]bool, len(listed))
	const chunk = 5000
	for start := 0; start < len(listed); start += chunk {
		end := start + chunk
		if end > len(listed) {
			end = len(listed)
		}
		hashes := make([]string, 0, end-start)
		for _, info := range listed[start:end] {
			hashes = append(hashes, info.Hash)
		}
		rows, err := s.db.Query(ctx, `SELECT hash FROM acd.blobs WHERE hash = ANY($1)`, hashes)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var hash string
			if err := rows.Scan(&hash); err != nil {
				rows.Close()
				return nil, err
			}
			out[hash] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

func (s *Store) adoptOrphans(ctx context.Context, listed []blob.Info) (map[string]bool, error) {
	if len(listed) == 0 {
		return map[string]bool{}, nil
	}
	hashes := make([]string, len(listed))
	sizes := make([]int64, len(listed))
	created := make([]time.Time, len(listed))
	for i, info := range listed {
		hashes[i] = info.Hash
		sizes[i] = info.Size
		created[i] = info.Modified
	}
	rows, err := s.db.Query(ctx, `INSERT INTO acd.blobs(hash,size,created_at)
		SELECT * FROM unnest($1::text[],$2::bigint[],$3::timestamptz[])
		ON CONFLICT (hash) DO NOTHING
		RETURNING hash`, hashes, sizes, created)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out[hash] = true
	}
	return out, rows.Err()
}

func (s *Store) reclaimOne(ctx context.Context, item GCItem, grace time.Duration) (bool, error) {
	// Phase 1: claim or renew a persistent lease. If the claimed blob regained a
	// reference (for example after a crash), release the claim instead.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:blob:"+item.Hash); err != nil {
		tx.Rollback(ctx)
		return false, err
	}
	var (
		state     string
		lease     *time.Time
		createdAt time.Time
		now       time.Time
	)
	err = tx.QueryRow(ctx, `SELECT reclaim_state,reclaim_lease_until,created_at,clock_timestamp()
		FROM acd.blobs WHERE hash=$1 FOR UPDATE`, item.Hash).Scan(&state, &lease, &createdAt, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		tx.Rollback(ctx)
		return false, nil
	}
	if err != nil {
		tx.Rollback(ctx)
		return false, err
	}
	var referenced bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.versions WHERE blob_hash=$1)`, item.Hash).
		Scan(&referenced); err != nil {
		tx.Rollback(ctx)
		return false, err
	}
	if referenced {
		if state == "claimed" {
			_, _ = tx.Exec(ctx, `UPDATE acd.blobs SET reclaim_state='live',reclaim_lease_until=NULL,
				updated_at=clock_timestamp() WHERE hash=$1`, item.Hash)
			_ = tx.Commit(ctx)
		} else {
			tx.Rollback(ctx)
		}
		return false, nil
	}
	if createdAt.After(now.Add(-grace)) {
		tx.Rollback(ctx)
		return false, nil
	}
	if state == "claimed" && lease != nil && lease.After(now) {
		tx.Rollback(ctx)
		return false, nil
	}
	if _, err = tx.Exec(ctx, `UPDATE acd.blobs SET reclaim_state='claimed',
		reclaim_lease_until=clock_timestamp()+interval '10 minutes',updated_at=clock_timestamp()
		WHERE hash=$1`, item.Hash); err != nil {
		tx.Rollback(ctx)
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}

	// Phase 2: hold the digest lock across the final reference check and unlink.
	// Writers that wait for this lock re-check and restore the object if needed.
	tx, err = s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:blob:"+item.Hash); err != nil {
		return false, err
	}
	var stillClaimed bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM acd.blobs b WHERE b.hash=$1 AND b.reclaim_state='claimed'
		AND NOT EXISTS (SELECT 1 FROM acd.versions v WHERE v.blob_hash=b.hash))`, item.Hash).Scan(&stillClaimed)
	if err != nil {
		return false, err
	}
	if !stillClaimed {
		_, _ = tx.Exec(ctx, `UPDATE acd.blobs SET reclaim_state='live',reclaim_lease_until=NULL,
			updated_at=clock_timestamp() WHERE hash=$1 AND reclaim_state='claimed'`, item.Hash)
		_ = tx.Commit(ctx)
		return false, nil
	}
	if err = s.blobs.Delete(ctx, item.Hash); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM acd.blobs WHERE hash=$1 AND reclaim_state='claimed'`, item.Hash); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
