// Package index extracts searchable text from original file bytes. It never
// transforms the stored bytes; Markdown and other text remain verbatim.
package index

import (
	"bytes"
	"mime"
	"path"
	"strings"
	"unicode/utf8"
)

var textExtensions = map[string]bool{
	"": true, ".md": true, ".markdown": true, ".txt": true, ".text": true,
	".html": true, ".htm": true, ".csv": true, ".tsv": true, ".json": true,
	".jsonl": true, ".xml": true, ".yaml": true, ".yml": true, ".toml": true,
	".rst": true, ".log": true, ".tex": true, ".go": true, ".rs": true,
	".py": true, ".js": true, ".mjs": true, ".ts": true, ".tsx": true,
	".jsx": true, ".css": true, ".sql": true, ".sh": true, ".bash": true,
	".ini": true, ".cfg": true, ".conf": true, ".env": true,
}

var mediaTypes = map[string]string{
	"": "text/plain", ".md": "text/markdown", ".markdown": "text/markdown",
	".txt": "text/plain", ".text": "text/plain", ".html": "text/html",
	".htm": "text/html", ".css": "text/css", ".csv": "text/csv",
	".tsv": "text/tab-separated-values", ".xml": "application/xml",
	".json": "application/json", ".jsonl": "application/x-ndjson",
	".yaml": "application/yaml", ".yml": "application/yaml",
	".toml": "application/toml", ".js": "text/javascript",
	".mjs": "text/javascript", ".ts": "text/typescript",
	".tsx": "text/typescript", ".jsx": "text/javascript",
	".go": "text/x-go", ".rs": "text/x-rust", ".py": "text/x-python",
	".sql": "application/sql", ".sh": "text/x-shellscript",
}

// Extract returns the extracted body, whether the body is searchable, and the
// effective media type. Unknown binary formats keep only their name and path
// searchable, and report that their text was not extracted.
func Extract(name string, data []byte) (string, bool, string) {
	mediaType := MediaType(name)
	if !Textual(name) {
		return "", false, mediaType
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", false, mediaType
	}
	return string(data), true, mediaType
}

// Textual reports whether the extension is one whose bytes may be indexed as
// UTF-8 text.
func Textual(name string) bool {
	return textExtensions[strings.ToLower(path.Ext(name))]
}

// MediaType returns the effective content type for a file name.
func MediaType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	mediaType := mediaTypes[ext]
	if mediaType == "" {
		if guessed := mime.TypeByExtension(ext); guessed != "" {
			mediaType = strings.TrimSpace(strings.Split(guessed, ";")[0])
		} else {
			mediaType = "application/octet-stream"
		}
	}
	return mediaType
}
