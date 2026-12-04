package index

import "testing"

func TestExtract(t *testing.T) {
	body, indexed, media := Extract("报告.md", []byte("# 中文\n内容"))
	if !indexed || body != "# 中文\n内容" || media != "text/markdown" {
		t.Fatalf("markdown: %q %v %q", body, indexed, media)
	}
	body, indexed, media = Extract("blob.bin", []byte{0, 1, 2})
	if indexed || body != "" || media == "" {
		t.Fatalf("binary: %q %v %q", body, indexed, media)
	}
	body, indexed, _ = Extract("broken.txt", []byte{0xff, 0xfe})
	if indexed || body != "" {
		t.Fatalf("invalid utf8 indexed: %q %v", body, indexed)
	}
	body, indexed, media = Extract("README", []byte("plain"))
	if !indexed || body != "plain" || media != "text/plain" {
		t.Fatalf("extensionless: %q %v %q", body, indexed, media)
	}
}
