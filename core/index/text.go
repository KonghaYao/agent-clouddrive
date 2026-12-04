// Package index extracts searchable text from original file bytes.
package index

import (
	"bytes"
	"path"
	"strings"
	"unicode/utf8"
)

// Text extracts known text formats synchronously with version publication. Binary
// formats remain searchable by path until an extractor is available.
func Text(name string, data []byte) string {
	switch strings.ToLower(path.Ext(name)) {
	case "", ".md", ".markdown", ".txt", ".html", ".htm", ".csv", ".tsv", ".json", ".jsonl", ".xml", ".yaml", ".yml", ".toml", ".rst", ".log", ".tex", ".go", ".rs", ".py", ".js", ".ts", ".css", ".sql":
		if utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
			return string(data)
		}
	}
	return ""
}
