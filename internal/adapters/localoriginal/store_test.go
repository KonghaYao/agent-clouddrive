package localoriginal

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
)

func TestLocalOriginalUploadAndRead(t *testing.T) {
	store, e := New(Config{Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	cred := ports.Credential{AccessToken: CredentialToken("https://idp.test/oidc", "user-1")}
	space, e := store.ResolvePersonalSpace(context.Background(), cred)
	if e != nil {
		t.Fatal(e)
	}
	info, e := store.CreateUpload(context.Background(), ports.UploadRequest{
		OperationID: "op-1", SpaceID: space.SpaceID, ParentResourceID: space.RootResourceID, Name: "note.md", Size: 5,
	})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = store.StreamUpload(context.Background(), info, 0, bytes.NewReader([]byte("hello")), 5, cred); e != nil {
		t.Fatal(e)
	}
	result, e := store.Reconcile(context.Background(), ports.ReconcileRequest{
		TransferCompleted: true,
		Upload:            info,
		TargetParent:      ports.ResourceRef{Instance: "local", SpaceID: space.SpaceID, ResourceID: space.RootResourceID},
		TargetName:        "note.md",
		ExpectedSize:      5,
		Credential:        cred,
	})
	if e != nil || result.State != "remote_confirmed" || result.Revision.RevisionID == "" {
		t.Fatalf("reconcile failed: %+v %v", result, e)
	}
	content, e := store.OpenRevision(context.Background(), result.Revision, nil, cred)
	if e != nil {
		t.Fatal(e)
	}
	defer content.Body.Close()
	raw, _ := io.ReadAll(content.Body)
	if string(raw) != "hello" || content.ETag != result.Revision.ETag {
		t.Fatalf("stored content wrong: %q etag=%q", raw, content.ETag)
	}
	stat, e := store.Stat(context.Background(), result.Metadata.ResourceRef, cred)
	if e != nil || stat.Size != 5 || stat.Name != "note.md" || stat.IsDirectory {
		t.Fatalf("stat wrong: %+v %v", stat, e)
	}
}
