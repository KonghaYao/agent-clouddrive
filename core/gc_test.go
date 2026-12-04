package core

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core/blob"
)

func blobStoreOf(t *testing.T, s *Store) *blob.Store {
	t.Helper()
	bs, ok := s.blobs.(*blob.Store)
	if !ok {
		t.Fatalf("test store does not use blob.Store")
	}
	return bs
}

func hasCandidate(report GCReport, hash string) bool {
	for _, item := range report.Candidates {
		if item.Hash == hash {
			return true
		}
	}
	return false
}

func TestGCOrphanAdoptionDryRunAndDelete(t *testing.T) {
	s := testStore(t)
	bs := blobStoreOf(t, s)
	ctx := context.Background()
	data := []byte("orphan content " + newID())
	hash, err := bs.Put(ctx, data)
	if err != nil {
		t.Fatal(err)
	}

	report, err := s.GC(ctx, GCInput{DryRun: true, Grace: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCandidate(report, hash) {
		t.Fatalf("filesystem orphan not reported: %+v", report.Candidates)
	}
	if report.Adopted != 0 {
		t.Fatalf("dry-run adopted %d blobs", report.Adopted)
	}
	if ok, _ := bs.Exists(ctx, hash); !ok {
		t.Fatal("dry-run removed the blob")
	}
	var registered int
	if err := s.Pool().QueryRow(ctx, `SELECT count(*) FROM acd.blobs WHERE hash=$1`, hash).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if registered != 0 {
		t.Fatalf("dry-run registered %d rows", registered)
	}

	report, err = s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if report.Adopted == 0 {
		t.Fatalf("apply did not adopt the orphan: %+v", report)
	}
	if ok, _ := bs.Exists(ctx, hash); ok {
		t.Fatal("orphan blob was not reclaimed")
	}
	if err := s.Pool().QueryRow(ctx, `SELECT count(*) FROM acd.blobs WHERE hash=$1`, hash).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if registered != 0 {
		t.Fatal("orphan registry row was not removed")
	}
}

func TestGCKeepsReferencedHistoricalAndSharedBlobs(t *testing.T) {
	s := testStore(t)
	bs := blobStoreOf(t, s)
	ctx := context.Background()
	p, space := owner(t, s, "gc-"+newID())
	first, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "gc-v1", Path: "/history.md", HasData: true, Data: []byte("first revision"),
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Write(ctx, p, space.ID, WriteInput{
		RequestID: "gc-v2", FileID: first.FileID, BaseVersion: first.VersionID,
		HasData: true, Data: []byte("second revision"),
	})
	if err != nil {
		t.Fatal(err)
	}
	share, err := s.CreateShare(ctx, p, space.ID, ShareInput{
		FileID: second.FileID, VersionID: first.VersionID, TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{first.Hash, second.Hash} {
		if hasCandidate(report, hash) {
			t.Fatalf("referenced blob %s was a GC candidate", hash)
		}
		if ok, _ := bs.Exists(ctx, hash); !ok {
			t.Fatalf("referenced blob %s was deleted", hash)
		}
	}
	if _, data, err := s.ReadVersion(ctx, p, space.ID, first.VersionID); err != nil || string(data) != "first revision" {
		t.Fatalf("historical version lost: %v", err)
	}
	download, err := s.ReadShared(ctx, share.Token)
	if err != nil || string(download.Data) != "first revision" {
		t.Fatalf("shared historical version lost: %v", err)
	}
}

func TestGCMigrationGuard(t *testing.T) {
	s := testStore(t)
	bs := blobStoreOf(t, s)
	ctx := context.Background()
	data := []byte("guarded orphan " + newID())
	hash, err := bs.Put(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.Pool().Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1,0))`, migrationGuardKey); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, migrationGuardKey)

	if _, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100}); err == nil || Code(err) != "temporary_failure" {
		t.Fatalf("GC was not blocked by the migration lock: %v", err)
	}
	if ok, _ := bs.Exists(ctx, hash); !ok {
		t.Fatal("blocked GC deleted a blob")
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1,0))`, migrationGuardKey); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := bs.Exists(ctx, hash); ok {
		t.Fatal("GC did not reclaim the orphan after the lock was released")
	}
}

func TestGCWaitsForInFlightWrite(t *testing.T) {
	s := testStore(t)
	bs := blobStoreOf(t, s)
	ctx := context.Background()
	p, space := owner(t, s, "gc-race-"+newID())
	data := []byte("in flight content " + newID())
	hash := fmt.Sprintf("%x", sha256Sum(data))
	if _, err := bs.Put(ctx, data); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	s.testHookBeforeCommit = func(context.Context) error {
		close(entered)
		<-release
		return nil
	}
	defer func() { s.testHookBeforeCommit = nil }()

	var writeErr error
	var result WriteResult
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		result, writeErr = s.Write(ctx, p, space.ID, WriteInput{
			RequestID: "race-write", Path: "/race.md", HasData: true, Data: data,
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("write did not reach the pre-commit hook")
	}

	gcDone := make(chan GCReport, 1)
	gcErr := make(chan error, 1)
	go func() {
		report, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100})
		gcDone <- report
		gcErr <- err
	}()
	select {
	case <-gcDone:
		t.Fatal("GC completed while a writer held the blob transaction")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if writeErr != nil {
		t.Fatalf("write: %v", writeErr)
	}
	report := <-gcDone
	if err := <-gcErr; err != nil {
		t.Fatalf("gc: %v", err)
	}
	if hasCandidate(report, hash) {
		t.Fatalf("in-flight blob was listed as a GC candidate: %+v", report.Candidates)
	}
	if ok, _ := bs.Exists(ctx, hash); !ok {
		t.Fatal("in-flight blob disappeared")
	}
	if _, got, err := s.ReadVersion(ctx, p, space.ID, result.VersionID); err != nil || string(got) != string(data) {
		t.Fatalf("committed version is unreadable: %v", err)
	}
}

func TestGCConcurrentWritersAndCopies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	p, space := owner(t, s, "gc-stress-"+newID())
	other, otherSpace := owner(t, s, "gc-stress-copy-"+newID())

	const workers = 4
	const perWorker = 8
	type committed struct {
		space, file, version string
		body                 string
	}
	var mu sync.Mutex
	var done []committed
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				body := fmt.Sprintf("worker %d item %d %s", worker, i, newID())
				write, err := s.Write(ctx, p, space.ID, WriteInput{
					RequestID: fmt.Sprintf("stress-%d-%d", worker, i),
					Path:      fmt.Sprintf("/w%d-%d.md", worker, i),
					HasData:   true, Data: []byte(body),
				})
				if err != nil {
					errs <- err
					return
				}
				mu.Lock()
				done = append(done, committed{space: space.ID, file: write.FileID, version: write.VersionID, body: body})
				mu.Unlock()
			}
		}(worker)
	}
	stopGC := make(chan struct{})
	var gcWg sync.WaitGroup
	gcWg.Add(1)
	go func() {
		defer gcWg.Done()
		for {
			select {
			case <-stopGC:
				return
			default:
			}
			if _, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 200}); err != nil {
				errs <- err
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	wg.Wait()
	close(stopGC)
	gcWg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent operation: %v", err)
	}
	if len(done) != workers*perWorker {
		t.Fatalf("committed %d writes, want %d", len(done), workers*perWorker)
	}
	for _, item := range done {
		_, data, err := s.ReadVersion(ctx, p, item.space, item.version)
		if err != nil {
			t.Fatalf("read committed version: %v", err)
		}
		if string(data) != item.body {
			t.Fatalf("version body changed")
		}
	}
	// A cross-space copy while GC runs must land complete bytes.
	if err := s.GrantRole(ctx, space.ID, other.ID, RoleReader); err != nil {
		t.Fatal(err)
	}
	first := done[0]
	copied, err := s.Write(ctx, other, otherSpace.ID, WriteInput{
		RequestID: "stress-copy", Path: "/copy.md",
		Source: &SourceVersion{SpaceID: first.space, VersionID: first.version},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, data, err := s.ReadVersion(ctx, other, otherSpace.ID, copied.VersionID); err != nil || string(data) != first.body {
		t.Fatalf("copied version mismatch: %v", err)
	}
}

func sha256Sum(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// TestGCRecoversFromInterruptedReclaim covers a collector that exits between
// its persisted claim and the unlink, and one that exits after the unlink but
// before deleting the registry row. A later run must converge without touching
// referenced blobs.
func TestGCRecoversFromInterruptedReclaim(t *testing.T) {
	s := testStore(t)
	bs := blobStoreOf(t, s)
	ctx := context.Background()
	insertClaim := func(hash string, size int, leaseAgo string) {
		t.Helper()
		if _, err := s.Pool().Exec(ctx, `INSERT INTO acd.blobs
			(hash,size,created_at,reclaim_state,reclaim_lease_until,updated_at)
			VALUES($1,$2,clock_timestamp(),'claimed',clock_timestamp()-interval '`+leaseAgo+`',clock_timestamp())
			ON CONFLICT (hash) DO UPDATE SET reclaim_state='claimed',
			reclaim_lease_until=clock_timestamp()-interval '`+leaseAgo+`',updated_at=clock_timestamp()`,
			hash, int64(size)); err != nil {
			t.Fatalf("insert claim: %v", err)
		}
	}
	rowCount := func(hash string) int {
		t.Helper()
		var count int
		if err := s.Pool().QueryRow(ctx, `SELECT count(*) FROM acd.blobs WHERE hash=$1`, hash).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	// A crash after the claim commit leaves a claimed blob on disk.
	claimed := []byte("interrupted after claim " + newID())
	claimedHash, err := bs.Put(ctx, claimed)
	if err != nil {
		t.Fatal(err)
	}
	insertClaim(claimedHash, len(claimed), "1 minute")
	if _, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := bs.Exists(ctx, claimedHash); ok {
		t.Fatal("claimed orphan survived the retry")
	}
	if rowCount(claimedHash) != 0 {
		t.Fatal("claimed orphan registry row survived the retry")
	}

	// A crash after unlink but before the registry delete leaves a row without
	// a file; the retry must tolerate the missing file and finish the delete.
	unlinked := []byte("interrupted after unlink " + newID())
	unlinkedHash, err := bs.Put(ctx, unlinked)
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.Delete(ctx, unlinkedHash); err != nil {
		t.Fatal(err)
	}
	insertClaim(unlinkedHash, len(unlinked), "1 minute")
	if _, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100}); err != nil {
		t.Fatal(err)
	}
	if rowCount(unlinkedHash) != 0 {
		t.Fatal("registry row survived the retry after unlink")
	}

	// Rerunning GC converges to no candidates and no deletions.
	report, err := s.GC(ctx, GCInput{DryRun: false, Grace: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if report.Deleted != 0 || len(report.Candidates) != 0 {
		t.Fatalf("GC did not converge: deleted=%d candidates=%d", report.Deleted, len(report.Candidates))
	}
}
