package core

import (
	"errors"

	"testing"
)

func TestLibraryLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	a := Actor{Space: newID(), ID: "writer", Write: true}
	reader := Actor{Space: a.Space, ID: "reader"}
	stranger := Actor{Space: newID(), ID: "writer", Write: true}
	if err := s.InitLibrary(ctx, a, []string{"/研究/竞品"}); err != nil {
		t.Fatal(err)
	}
	if err := s.InitLibrary(ctx, a, []string{"/研究", "/研究/竞品"}); err != nil {
		t.Fatal(err)
	}
	if err := s.InitLibrary(ctx, a, []string{"/其他"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("template replaced: %v", err)
	}
	for _, bad := range []string{"/根.md", "/研究/竞品", "/研究/未知/文档.md"} {
		if _, err := s.Write(ctx, a, WriteInput{Path: bad, RequestID: "bad", Data: []byte("text")}); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %s: %v", bad, err)
		}
	}
	const dest = "/研究/竞品/报告.md"
	art, err := s.CreateArtifact(ctx, a, ArtifactInput{Name: "raw.md", Data: []byte("原始文档")})
	if err != nil {
		t.Fatal(err)
	}
	archive := WriteInput{Path: dest, RequestID: "archive", ArtifactID: art.ID}
	if _, err = s.Write(ctx, reader, archive); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader write: %v", err)
	}
	v, err := s.Write(ctx, a, archive)
	if err != nil || v.Hash != art.Hash || v.ArtifactID != art.ID {
		t.Fatalf("archive %+v: %v", v, err)
	}
	if err = s.InitLibrary(ctx, stranger, []string{"/研究/竞品"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Write(ctx, stranger, archive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-space archive: %v", err)
	}
	if _, _, err = s.ReadVersion(ctx, stranger, v.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-space read: %v", err)
	}
	if _, err = s.History(ctx, stranger, v.FileID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-space history: %v", err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE acd_library.artifacts SET expires=now()-interval '1 second' WHERE space=$1 AND id=$2`, a.Space, art.ID); err != nil {
		t.Fatal(err)
	}
	edit := WriteInput{Path: dest, RequestID: "edit", Data: []byte("新版本"), BaseVersion: v.ID}
	next, err := s.Write(ctx, a, edit)
	if err != nil || next.FileID != v.FileID || next.ID == v.ID {
		t.Fatalf("edit %+v: %v", next, err)
	}
	if replay, err := s.Write(ctx, a, archive); err != nil || replay.ID != v.ID {
		t.Fatalf("archive retry %+v: %v", replay, err)
	}
	if _, data, err := s.ReadVersion(ctx, reader, v.ID); err != nil || string(data) != "原始文档" {
		t.Fatalf("pinned version %q: %v", data, err)
	}
	tree, err := s.Tree(ctx, reader)
	if err != nil || len(tree.Files) != 1 || tree.Files[0].ID != next.ID {
		t.Fatalf("tree %+v: %v", tree, err)
	}
	history, err := s.History(ctx, reader, v.FileID)
	if err != nil || len(history) != 2 || history[0].ID != next.ID || history[1].ID != v.ID {
		t.Fatalf("history %+v: %v", history, err)
	}
	edit.Data = []byte("修改后重试")
	if _, err := s.Write(ctx, a, edit); !errors.Is(err, ErrConflict) {
		t.Fatalf("reused request ID: %v", err)
	}
	archive.RequestID = "expired"
	if _, err := s.Write(ctx, a, archive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired archive: %v", err)
	}
}

func TestLibraryConcurrentEdits(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	a := Actor{Space: newID(), ID: "author", Write: true}
	if err := s.InitLibrary(ctx, a, []string{"/"}); err != nil {
		t.Fatal(err)
	}
	type result struct {
		v   Version
		err error
	}
	results := make(chan result, 8)
	write := func(in WriteInput) { v, err := s.Write(ctx, a, in); results <- result{v, err} }
	for range 8 {
		go write(WriteInput{Path: "/file.txt", Data: []byte{}, RequestID: "create"})
	}
	var base Version
	for range 8 {
		r := <-results
		if r.err != nil || (base.ID != "" && base.ID != r.v.ID) {
			t.Fatalf("retry %+v", r)
		}
		base = r.v
	}
	for range 8 {
		go write(WriteInput{Path: base.Path, BaseVersion: base.ID, Data: []byte(newID()), RequestID: newID()})
	}
	winners := 0
	for range 8 {
		r := <-results
		if r.err == nil {
			winners++
		} else if !errors.Is(r.err, ErrConflict) {
			t.Fatal(r.err)
		}
	}
	history, err := s.History(ctx, a, base.FileID)
	if winners != 1 || err != nil || len(history) != 2 {
		t.Fatalf("winners %d history %+v: %v", winners, history, err)
	}
}
