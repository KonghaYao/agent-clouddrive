package main

import (
	"strings"
	"testing"
)

func TestConfig(t *testing.T) {
	row := `{"token":"example-token-12345","space":"p","id":"a"}`
	for _, bad := range []string{"[]", "null", "[" + row + "," + row + "]", "[" + row + "]{}", "[{}]", strings.Replace("["+row+"]", "space", "project", 1)} {
		if _, err := identities(strings.NewReader(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	a, err := identities(strings.NewReader("[" + row + "]"))
	if err != nil || len(a) != 1 || a["example-token-12345"].Write || a["example-token-12345"].Space != "p" {
		t.Fatal("invalid identity mapping")
	}
}
