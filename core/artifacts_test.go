package core

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestArtifactName(t *testing.T) {
	for _, name := range []string{"", "  ", ".", "..", "a/b", "a\\b", "\x00", "x\r\ny", "\xff", strings.Repeat("a", 256)} {
		if validArtifactName(name) {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"竞品 调研.md", "report.v2", strings.Repeat("a", 255)} {
		if !validArtifactName(name) {
			t.Errorf("rejected %q", name)
		}
	}
}

func TestArtifactValidation(t *testing.T) {
	s := new(Store)
	a := Actor{Space: "s", ID: "agent", Write: true}
	for _, in := range []ArtifactInput{{Name: "../bad"}, {Name: "x", Session: "bad\x00"}, {Name: "x", Task: strings.Repeat("a", 513)}, {Name: "x", TTLSeconds: -1}, {Name: "x", TTLSeconds: maxTTLSeconds + 1}, {Name: "x", Data: make([]byte, MaxBytes+1)}} {
		if _, err := s.CreateArtifact(t.Context(), a, in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid upload: %v", err)
		}
	}
	for _, ttl := range []int64{-1, 0, maxTTLSeconds + 1} {
		if _, err := s.CreateShare(t.Context(), a, "x", ttl); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid share lifetime: %v", err)
		}
	}
}

func TestArtifactAccessAndProvenance(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	owner := Actor{Space: newID(), ID: "agent", Write: true}
	reader := Actor{Space: owner.Space, ID: "viewer"}
	other := Actor{Space: newID(), ID: owner.ID, Write: true}
	in := ArtifactInput{Name: "资料.md", Data: []byte("# 原始内容"), Session: "s1", Task: "t1"}
	item, err := s.CreateArtifact(ctx, owner, in)
	if err != nil {
		t.Fatal(err)
	}
	if item.ID == "" || item.Hash == "" || item.Author != owner.ID || item.Name != in.Name || item.Session != in.Session || item.Task != in.Task || item.Expires != nil || item.Created.IsZero() {
		t.Fatalf("provenance: %+v", item)
	}
	if _, err = s.CreateArtifact(ctx, reader, in); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader upload: %v", err)
	}
	if _, err = s.CreateArtifact(ctx, other, in); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ReadArtifact(ctx, other, item.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-space read: %v", err)
	}
	if _, raw, err := s.ReadArtifact(ctx, reader, item.ID); err != nil || string(raw) != string(in.Data) {
		t.Fatalf("original: %q, %v", raw, err)
	}
	for _, tc := range []struct {
		session, task string
		want          int
	}{{"", "", 1}, {"s1", "", 1}, {"", "t1", 1}, {"s1", "t1", 1}, {"s1", "t2", 0}, {"s2", "t1", 0}} {
		got, err := s.ListArtifacts(ctx, reader, tc.session, tc.task)
		if err != nil || len(got) != tc.want || len(got) > 0 && got[0].ID != item.ID {
			t.Fatalf("list %+v: %+v, %v", tc, got, err)
		}
	}
}

func TestArtifactShareLifecycle(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	owner := Actor{Space: newID(), ID: "agent", Write: true}
	reader := Actor{Space: owner.Space, ID: "viewer"}
	other := Actor{Space: newID(), ID: owner.ID, Write: true}
	item, err := s.CreateArtifact(ctx, owner, ArtifactInput{Name: "draft.md", Data: []byte("# draft"), TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if item.Expires == nil || item.Expires.Sub(item.Created) != time.Hour {
		t.Fatal("wrong artifact expiry")
	}
	if _, err = s.CreateShare(ctx, reader, item.ID, 1); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader share: %v", err)
	}
	if _, err = s.CreateShare(ctx, other, item.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-space share: %v", err)
	}
	sh, err := s.CreateShare(ctx, owner, item.ID, 7200)
	if err != nil {
		t.Fatal(err)
	}
	if sh.Token == "" || !sh.Expires.Equal(*item.Expires) {
		t.Fatal("share lifetime must be capped by artifact lifetime")
	}
	if err = s.RevokeShare(ctx, other, sh.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-space revoke: %v", err)
	}
	if err = s.RevokeShare(ctx, reader, sh.Token); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader revoke: %v", err)
	}
	if _, raw, err := s.ReadShare(ctx, sh.Token); err != nil || string(raw) != "# draft" {
		t.Fatalf("share download: %q, %v", raw, err)
	}
	denied := func(token string) {
		t.Helper()
		if _, _, err := s.ReadShare(ctx, token); !errors.Is(err, ErrNotFound) {
			t.Fatalf("invalid share still works: %v", err)
		}
	}
	denied(shareDigest(sh.Token))
	short, err := s.CreateShare(ctx, owner, item.ID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if !short.Expires.Before(*item.Expires) || short.Token == sh.Token {
		t.Fatal("expected independent short share")
	}
	if err = s.RevokeShare(ctx, owner, sh.Token); err != nil {
		t.Fatal(err)
	}
	denied(sh.Token)
	if _, _, err = s.ReadShare(ctx, short.Token); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE acd_library.shares SET expires=now() WHERE space=$1`, owner.Space); err != nil {
		t.Fatal(err)
	}
	denied(short.Token)
	active, err := s.CreateShare(ctx, owner, item.ID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE acd_library.artifacts SET expires=now() WHERE space=$1`, owner.Space); err != nil {
		t.Fatal(err)
	}
	denied(active.Token)
	if _, _, err = s.ReadArtifact(ctx, owner, item.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired read: %v", err)
	}
	if _, err = s.CreateShare(ctx, owner, item.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired share: %v", err)
	}
	if items, err := s.ListArtifacts(ctx, owner, "", ""); err != nil || len(items) != 0 {
		t.Fatalf("expired list: %+v, %v", items, err)
	}
}
