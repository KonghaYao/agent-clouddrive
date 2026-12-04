package template

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestLibraryTemplate(t *testing.T) {
	got, err := Folders([]string{"/资料/专题", "/cafe\u0301", "/资料", "/café"})
	if err != nil || !slices.Equal(got, []string{"/café", "/资料", "/资料/专题"}) {
		t.Fatalf("folders %v: %v", got, err)
	}
	for _, bad := range []string{"", "docs", "/../docs", "/docs//notes", "/docs/", "/docs/ notes", "/docs/..", "/a\\b", "/.clouddrive-trash", "/a\x00b", "/" + strings.Repeat("x", 256)} {
		if _, err := Folders([]string{bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted invalid path %q: %v", bad, err)
		}
	}
}
