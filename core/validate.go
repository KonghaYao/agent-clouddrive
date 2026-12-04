package core

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	// MaxBytes is the maximum original file size accepted by the service.
	MaxBytes = 16 << 20
	// MaxMCPText is the maximum inline text accepted by the MCP adapter.
	MaxMCPText = 1 << 20
	// MaxMetadataBytes bounds a file's custom metadata object.
	MaxMetadataBytes = 16 << 10
	// MaxMetadataDepth bounds nested JSON metadata.
	MaxMetadataDepth = 8
	maxPathBytes     = 1800
	maxNameBytes     = 255
	maxIDBytes       = 128
	// maxRequestKey bounds request_id by UTF-8 characters, not bytes.
	maxRequestKey = 200
)

// NormalizePath canonicalizes an absolute UTF-8 NFC path and rejects ambiguous
// or dangerous byte sequences. It never performs URL decoding.
func NormalizePath(raw string) (string, error) {
	if raw == "" || raw[0] != '/' {
		return "", invalidf("path must be absolute")
	}
	if !utf8.ValidString(raw) {
		return "", invalidf("path is not valid UTF-8")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", invalidf("path must not contain a backslash")
	}
	if strings.IndexFunc(raw, unicode.IsControl) != -1 {
		return "", invalidf("path must not contain control characters")
	}
	lower := strings.ToLower(raw)
	for _, enc := range []string{"%2f", "%5c", "%00", "%2e"} {
		if strings.Contains(lower, enc) {
			return "", invalidf("path contains an encoded separator or dot segment")
		}
	}
	if raw != "/" && strings.HasSuffix(raw, "/") {
		return "", invalidf("path must not end with a slash")
	}
	if strings.Contains(raw, "//") {
		return "", invalidf("path must not contain empty segments")
	}
	if raw == "/" {
		return "/", nil
	}
	segments := strings.Split(raw[1:], "/")
	var b strings.Builder
	b.Grow(len(raw))
	for _, segment := range segments {
		segment = norm.NFC.String(segment)
		if segment == "" || segment == "." || segment == ".." {
			return "", invalidf("path contains an empty or dot segment")
		}
		if len(segment) > maxNameBytes {
			return "", invalidf("path component exceeds %d bytes", maxNameBytes)
		}
		if strings.TrimSpace(segment) != segment {
			return "", invalidf("path component has leading or trailing whitespace")
		}
		if strings.IndexFunc(segment, unicode.IsControl) != -1 {
			return "", invalidf("path component contains control characters")
		}
		b.WriteByte('/')
		b.WriteString(segment)
	}
	clean := b.String()
	if len(clean) > maxPathBytes {
		return "", invalidf("path exceeds %d bytes", maxPathBytes)
	}
	return clean, nil
}

// ParentPath returns the canonical parent directory. The parent of "/a" is
// "/", and the parent of "/" is itself.
func ParentPath(p string) string {
	if p == "/" {
		return "/"
	}
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

func BaseName(p string) string {
	if p == "/" {
		return ""
	}
	return p[strings.LastIndexByte(p, '/')+1:]
}

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= maxNameBytes &&
		utf8.ValidString(name) && strings.TrimSpace(name) == name &&
		!strings.ContainsAny(name, "/\\") &&
		strings.IndexFunc(name, unicode.IsControl) == -1
}

func validID(id string) bool {
	return id != "" && len(id) <= maxIDBytes && utf8.ValidString(id) &&
		strings.TrimSpace(id) == id &&
		!strings.ContainsAny(id, " \t\r\n\\") &&
		strings.IndexFunc(id, unicode.IsControl) == -1
}

func validRequestID(id string) bool {
	return id != "" && utf8.ValidString(id) && utf8.RuneCountInString(id) <= maxRequestKey &&
		strings.IndexFunc(id, unicode.IsControl) == -1
}

func validActorID(id string) bool { return validID(id) }

// ValidActorID reports whether an identity id is safe to store and log.
func ValidActorID(id string) bool { return validActorID(id) }

// ValidID reports whether an application object id is well formed.
func ValidID(id string) bool { return validID(id) }

// CanonicalMetadata validates a custom metadata object and returns its
// canonical JSON. Only JSON-compatible values are accepted. The canonical form
// is used for storage, request fingerprints and filters.
func CanonicalMetadata(m map[string]any) ([]byte, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	if err := validateMetadataValue(m, 0); err != nil {
		return nil, err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, invalidf("metadata is not valid JSON")
	}
	if len(b) > MaxMetadataBytes {
		return nil, invalidf("metadata exceeds %d bytes", MaxMetadataBytes)
	}
	return b, nil
}

func validateMetadataValue(v any, depth int) error {
	if depth > MaxMetadataDepth {
		return invalidf("metadata nesting exceeds %d", MaxMetadataDepth)
	}
	switch value := v.(type) {
	case nil, string, bool, json.Number, float64:
		return nil
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return nil
	case []any:
		for _, item := range value {
			if err := validateMetadataValue(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for k, item := range value {
			if k == "" || len(k) > 128 || strings.IndexFunc(k, unicode.IsControl) != -1 {
				return invalidf("metadata key is invalid")
			}
			if err := validateMetadataValue(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	default:
		return invalidf("metadata contains an unsupported value")
	}
}

// CanonicalMetadataRaw parses and validates a JSON object. Unknown or
// duplicate keys are not given special meaning; the canonical object is stored.
func CanonicalMetadataRaw(raw json.RawMessage) (map[string]any, []byte, error) {
	if len(raw) == 0 {
		return nil, nil, invalidf("metadata object is required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, nil, invalidf("metadata must be a JSON object")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, nil, invalidf("metadata must contain exactly one JSON object")
	}
	canonical, err := CanonicalMetadata(m)
	if err != nil {
		return nil, nil, err
	}
	return m, canonical, nil
}

// ValidateSearchMetadata accepts only top-level scalar equality filters.
func ValidateSearchMetadata(m map[string]any) (map[string]any, error) {
	if len(m) == 0 {
		return nil, nil
	}
	if len(m) > 16 {
		return nil, invalidf("at most 16 metadata filters are allowed")
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k == "" || len(k) > 128 {
			return nil, invalidf("metadata filter key is invalid")
		}
		switch v.(type) {
		case nil, string, bool, float64, json.Number:
		default:
			return nil, invalidf("metadata filters must be scalar values")
		}
		out[k] = v
	}
	if _, err := CanonicalMetadata(out); err != nil {
		return nil, err
	}
	return out, nil
}
