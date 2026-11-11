package s3original

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

// TestStoreS3Integration exercises real S3/RustFS behavior. It is opt-in so the
// normal suite remains hermetic. Secrets are read from the environment and are
// never logged.
func TestStoreS3Integration(t *testing.T) {
	endpoint := os.Getenv("DRIVE_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set DRIVE_TEST_S3_ENDPOINT, DRIVE_TEST_S3_BUCKET, DRIVE_TEST_S3_ACCESS_KEY, DRIVE_TEST_S3_SECRET_KEY to run real S3 checks")
	}
	bucket := os.Getenv("DRIVE_TEST_S3_BUCKET")
	accessKey := os.Getenv("DRIVE_TEST_S3_ACCESS_KEY")
	secretKey := os.Getenv("DRIVE_TEST_S3_SECRET_KEY")
	if bucket == "" || accessKey == "" || secretKey == "" {
		t.Fatal("DRIVE_TEST_S3_ENDPOINT is set but DRIVE_TEST_S3_BUCKET, DRIVE_TEST_S3_ACCESS_KEY or DRIVE_TEST_S3_SECRET_KEY is missing")
	}
	region := os.Getenv("DRIVE_TEST_S3_REGION")
	if region == "" {
		region = "us-east-1"
	}
	suffix, e := randomSuffix()
	if e != nil {
		t.Fatalf("random suffix: %v", e)
	}
	space := "it" + suffix
	st, e := New(Config{
		Endpoint:       endpoint,
		Region:         region,
		Bucket:         bucket,
		Prefix:         "s3original-it/" + suffix + "/",
		AccessKey:      accessKey,
		SecretKey:      secretKey,
		ForcePathStyle: true,
		Instance:       "s3-integration",
		TempDir:        t.TempDir(),
	})
	if e != nil {
		t.Fatalf("new store: %v", e)
	}
	ctx := context.Background()
	cred := ports.Credential{}
	root := ports.ResourceRef{Instance: "s3-integration", SpaceID: space, ResourceID: "root"}
	data := []byte("integration payload 世界\n")

	// Best-effort cleanup of every object this test creates. No LIST is used.
	cleanupKeys := []string{st.metaKey(space, "root")}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, key := range cleanupKeys {
			_ = st.client.delete(ctx, key)
		}
	})

	info, e := st.CreateUpload(ctx, ports.UploadRequest{
		OperationID: "integration-op", SpaceID: space, ParentResourceID: "root", Name: "integration.txt", Size: int64(len(data)),
	})
	if e != nil {
		t.Fatalf("create upload: %v", e)
	}
	if _, e = st.StreamUpload(ctx, info, 0, bytes.NewReader(data), int64(len(data)), cred); e != nil {
		t.Fatalf("stream upload: %v", e)
	}
	result, e := st.Reconcile(ctx, ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            info,
		TargetParent:      root,
		TargetName:        "integration.txt",
		ExpectedSize:      int64(len(data)),
		Credential:        cred,
	})
	if e != nil || result.State != "remote_confirmed" {
		t.Fatalf("reconcile: state=%q reason=%q err=%v", result.State, result.Reason, e)
	}
	cleanupKeys = append(cleanupKeys,
		st.metaKey(space, result.Metadata.ResourceID),
		st.blobKey(space, blobName(result.Revision.ETag)),
		st.childKey(space, "root", "integration.txt"),
	)

	full, e := st.OpenRevision(ctx, result.Revision, nil, cred)
	if e != nil {
		t.Fatalf("open full: %v", e)
	}
	body, readErr := io.ReadAll(full.Body)
	_ = full.Body.Close()
	if readErr != nil || !bytes.Equal(body, data) || full.StatusCode != http.StatusOK || full.Size != int64(len(data)) {
		t.Fatalf("full download mismatch (status=%d size=%d readErr=%v)", full.StatusCode, full.Size, readErr)
	}

	if len(data) < 6 {
		t.Fatal("integration payload too small for range checks")
	}
	ranged, e := st.OpenRevision(ctx, result.Revision, &ports.ByteRange{Start: 1, End: 4}, cred)
	if e != nil {
		t.Fatalf("open range: %v", e)
	}
	body, readErr = io.ReadAll(ranged.Body)
	_ = ranged.Body.Close()
	wantRange := fmt.Sprintf("bytes 1-4/%d", len(data))
	if readErr != nil || !bytes.Equal(body, data[1:5]) || ranged.StatusCode != http.StatusPartialContent || ranged.ContentRange != wantRange || ranged.TotalSize != int64(len(data)) {
		t.Fatalf("range download mismatch (status=%d range=%q total=%d readErr=%v)", ranged.StatusCode, ranged.ContentRange, ranged.TotalSize, readErr)
	}

	dir, e := st.CreateDirectory(ctx, ports.DirectoryRequest{Parent: root, Name: "dir1"})
	if e != nil {
		t.Fatalf("create directory: %v", e)
	}
	cleanupKeys = append(cleanupKeys, st.metaKey(space, dir.ResourceID), st.childKey(space, "root", "dir1"))
	moved, e := st.Move(ctx, ports.MoveRequest{
		Source: result.Metadata.ResourceRef, DestinationParent: dir.ResourceRef, Name: "moved.txt", ExpectedETag: result.Revision.ETag,
	})
	if e != nil {
		t.Fatalf("move: %v", e)
	}
	cleanupKeys = append(cleanupKeys, st.childKey(space, dir.ResourceID, "moved.txt"))
	if moved.RelativePath != "/dir1/moved.txt" || moved.Name != "moved.txt" || moved.ETag != result.Revision.ETag {
		t.Fatalf("moved metadata path=%q name=%q etagMatch=%v", moved.RelativePath, moved.Name, moved.ETag == result.Revision.ETag)
	}
	stat, e := st.Stat(ctx, moved.ResourceRef, cred)
	if e != nil || stat.RelativePath != "/dir1/moved.txt" || stat.Size != int64(len(data)) {
		t.Fatalf("stat after move: path=%q size=%d err=%v", stat.RelativePath, stat.Size, e)
	}
	revisions, e := st.Revisions(ctx, moved.ResourceRef, cred)
	if e != nil || len(revisions) != 1 || revisions[0].ETag != result.Revision.ETag {
		t.Fatalf("revisions after move: count=%d err=%v", len(revisions), e)
	}
}

func randomSuffix() (string, error) {
	b := make([]byte, 8)
	if _, e := io.ReadFull(rand.Reader, b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}
