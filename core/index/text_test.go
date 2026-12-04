package index

import "testing"

func TestText(t *testing.T) {
	for _, v := range []struct{ path, in, want string }{
		{"a.MD", "研究", "研究"}, {"a.pdf", "binary", ""}, {"a.txt", "a\x00b", ""}, {"a.txt", "\xff", ""}, {"a.json", "{}", "{}"},
	} {
		if got := Text(v.path, []byte(v.in)); got != v.want {
			t.Errorf("%s: %q", v.path, got)
		}
	}
}
