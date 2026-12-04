package libraryhttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode"

	"github.com/agentclouddrive/agent-clouddrive/core"
)

func jsonResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func failure(w http.ResponseWriter, status int, code string) {
	jsonResponse(w, status, map[string]string{"error": code})
}

// Require a single object. Unknown fields (including attempts to set an actor
// or scope) and trailing values are errors. Bound even chunked requests.
func decode[T any](w http.ResponseWriter, r *http.Request, max int64) (T, bool) {
	var zero T
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		failure(w, 415, "expected_json")
		return zero, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			failure(w, 413, "payload_too_large")
		} else {
			failure(w, 400, "invalid_body")
		}
		return zero, false
	}
	var value *T
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&value) != nil || value == nil || dec.Decode(new(any)) != io.EOF {
		failure(w, 400, "invalid_json")
		return zero, false
	}
	return *value, true
}

// Always serve untrusted originals as attachments, even HTML or SVG.
func download(w http.ResponseWriter, name string, data []byte) {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	_, _ = w.Write(data)
}

func authenticate(r *http.Request, auth map[string]core.Actor) (core.Actor, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return core.Actor{}, false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		return core.Actor{}, false
	}
	actor, ok := auth[token]
	return actor, ok
}
