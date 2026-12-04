package core

import (
	"strings"
	"testing"
)

func TestRequestIDLimitCountsUTF8Characters(t *testing.T) {
	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"ascii at limit", strings.Repeat("a", 200), true},
		{"ascii over limit", strings.Repeat("a", 201), false},
		{"multibyte at limit", strings.Repeat("中", 200), true},
		{"multibyte over limit", strings.Repeat("中", 201), false},
		{"emoji at limit", strings.Repeat("😀", 200), true},
		{"empty", "", false},
		{"control character", "abc\x00", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validRequestID(tc.id); got != tc.want {
				t.Fatalf("validRequestID(%d chars) = %v, want %v", len([]rune(tc.id)), got, tc.want)
			}
		})
	}

	// 200 multibyte characters exceed 200 bytes but are still within the
	// character-based limit.
	multibyte := strings.Repeat("中", 200)
	if len(multibyte) <= maxRequestKey {
		t.Fatalf("test setup: expected >%d bytes, got %d", maxRequestKey, len(multibyte))
	}
	if !validRequestID(multibyte) {
		t.Fatal("200 multibyte characters must be accepted")
	}
}
