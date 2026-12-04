package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
)

// TestZZCrashHelper is re-executed as a child process. It writes a blob and
// exits without committing anything, which leaves a real filesystem orphan.
func TestZZCrashHelper(t *testing.T) {
	if os.Getenv("ACD_ACCEPT_CRASH_HELPER") != "1" {
		t.Skip("helper process only")
	}
	dir := os.Getenv("ACD_ACCEPT_CRASH_DIR")
	bs, err := blob.New(dir)
	if err != nil {
		os.Exit(2)
	}
	if _, err := bs.Put(context.Background(), []byte("crashed write payload")); err != nil {
		os.Exit(3)
	}
	os.Exit(9)
}

// A17: an interrupted write leaves no visible version, is collected by GC, and
// a committed write replays after a lost response and survives a restart.
func TestA17CrashRollbackRestart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	owner := e.actor(t)
	space := e.space(t, owner, "free")

	// A real child process puts a blob and dies before any transaction.
	crashData := []byte("crashed write payload")
	crashHash := sha256Hex(crashData)
	cmd := exec.Command(os.Args[0], "-test.run", "^TestZZCrashHelper$")
	cmd.Env = append(os.Environ(), "ACD_ACCEPT_CRASH_HELPER=1", "ACD_ACCEPT_CRASH_DIR="+e.dir)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 9 {
		t.Fatalf("crash helper: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, crashHash)); err != nil {
		t.Fatalf("crash did not leave the blob: %v", err)
	}
	before, err := e.store.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dry, err := e.store.GC(ctx, core.GCInput{DryRun: true, Grace: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if !reportHas(dry, crashHash) {
		t.Fatalf("dry-run did not report the crashed blob: %+v", dry.Candidates)
	}
	if _, err := os.Stat(filepath.Join(e.dir, crashHash)); err != nil {
		t.Fatalf("dry-run deleted the blob: %v", err)
	}
	applied, err := e.store.GC(ctx, core.GCInput{DryRun: false, Grace: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if applied.Deleted < 1 {
		t.Fatalf("GC did not delete the orphan: %+v", applied)
	}
	if _, err := os.Stat(filepath.Join(e.dir, crashHash)); !os.IsNotExist(err) {
		t.Fatalf("orphan blob still present: %v", err)
	}
	afterGC, err := e.store.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Versions != afterGC.Versions || before.Files != afterGC.Files {
		t.Fatalf("GC changed visible state: before=%+v after=%+v", before, afterGC)
	}

	// A transaction that rolls back after the blob was written leaves no head.
	kept := e.write(t, owner, space.ID, "a17-kept", "/rollback.md", []byte("keep this"))
	_, err = e.store.Write(ctx, owner, space.ID, core.WriteInput{
		RequestID: "a17-loser", Path: "/rollback.md", Data: []byte("losing bytes"), HasData: true,
	})
	assertCode(t, err, core.ErrPathConflict.Code, "rolled back duplicate")
	file := e.file(t, owner, space.ID, kept.FileID)
	if file.Head.ID != kept.VersionID || file.Head.Seq != 1 {
		t.Fatalf("head changed by rollback: %+v", file.Head)
	}
	if versions := e.versions(t, owner, space.ID, kept.FileID); len(versions.Versions) != 1 {
		t.Fatalf("rollback appended a version: %+v", versions.Versions)
	}
	mustBytes(t, e.read(t, owner, space.ID, kept.VersionID), []byte("keep this"), "kept bytes")
	loserHash := sha256Hex([]byte("losing bytes"))
	if _, err := os.Stat(filepath.Join(e.dir, loserHash)); err != nil {
		t.Fatalf("rollback did not leave its blob: %v", err)
	}
	if report, err := e.store.GC(ctx, core.GCInput{DryRun: false, Grace: 0, Limit: 100}); err != nil || !reportHas(report, loserHash) {
		t.Fatalf("rollback orphan was not collected: %+v %v", report, err)
	}

	// A committed write whose response was lost replays to the same result.
	lost := e.write(t, owner, space.ID, "a17-lost", "/lost.md", []byte("delivered once"))
	replay, err := e.store.Write(ctx, owner, space.ID, core.WriteInput{
		RequestID: "a17-lost", Path: "/lost.md", Data: []byte("delivered once"), HasData: true,
	})
	if err != nil || replay != lost {
		t.Fatalf("lost-response replay: %+v %v", replay, err)
	}

	// Restarting the service over the same database and blobs preserves heads.
	restarted := newStoreAt(t, e.dir)
	_, data, err := restarted.ReadVersion(ctx, owner, space.ID, kept.VersionID)
	if err != nil {
		t.Fatal(err)
	}
	mustBytes(t, data, []byte("keep this"), "after restart")
	file, err = restarted.GetFile(ctx, owner, space.ID, kept.FileID)
	if err != nil {
		t.Fatal(err)
	}
	if file.Head.ID != kept.VersionID {
		t.Fatalf("head after restart: %+v", file.Head)
	}
	next, err := restarted.Write(ctx, owner, space.ID, core.WriteInput{
		RequestID: "a17-next", FileID: kept.FileID, BaseVersion: kept.VersionID, Data: []byte("version two"), HasData: true,
	})
	if err != nil || next.Seq != 2 {
		t.Fatalf("write after restart: %+v %v", next, err)
	}
	if versions := e.versions(t, owner, space.ID, kept.FileID); len(versions.Versions) != 2 {
		t.Fatalf("history after restart: %+v", versions.Versions)
	}
	t.Logf("A17 crashed_blob=%s gc_deleted=%d kept=%s lost=%s", crashHash, applied.Deleted, kept.VersionID, lost.VersionID)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func reportHas(report core.GCReport, hash string) bool {
	for _, item := range report.Candidates {
		if item.Hash == hash {
			return true
		}
	}
	return false
}
