package libraryhttp

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
)

var writer = core.Actor{Space: "space", ID: "agent", Write: true}

type stub struct{ core.Service }

func (stub) CreateArtifact(_ context.Context, a core.Actor, in core.ArtifactInput) (core.Artifact, error) {
	if a != writer || string(in.Data) != "raw" {
		return core.Artifact{}, core.ErrInvalid
	}
	return core.Artifact{ID: "artifact"}, nil
}
func (stub) ReadShare(_ context.Context, token string) (core.Artifact, []byte, error) {
	if token != "live" {
		return core.Artifact{}, nil, fmt.Errorf("share expired: %w", core.ErrNotFound)
	}
	return core.Artifact{Name: "共享.html"}, []byte("<html>"), nil
}
func (stub) Search(_ context.Context, _ core.Actor, q string) ([]core.Version, error) {
	if q == "error" {
		return nil, errors.New("private db details")
	}
	return nil, nil
}

func request(h http.Handler, method, path, auth, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAccessAndInput(t *testing.T) {
	auth := map[string]core.Actor{"writer": writer, "reader": {Space: "space", ID: "human"}}
	h := New(auth, stub{})
	auth["reader"] = writer
	const valid = `{"name":"test.md","data":"cmF3"}`
	for _, tc := range []struct {
		auth, body string
		status     int
	}{
		{"", valid, 401}, {"Basic writer", valid, 401}, {"Bearer missing", valid, 401},
		{"Bearer reader", valid, 403}, {"Bearer writer", valid, 200},
		{"Bearer writer", `{"data":"cmF3","space":"other"}`, 400},
		{"Bearer writer", `{"data":"%%%"}`, 400},
		{"Bearer writer", valid + " {}", 400}, {"Bearer writer", "null", 400},
	} {
		w := request(h, "POST", "/v2/artifacts", tc.auth, tc.body)
		if w.Code != tc.status {
			t.Errorf("%+v returned %d", tc, w.Code)
		}
	}
	if w := request(h, "PUT", "/v2/library", "Bearer writer", strings.Repeat(" ", metadataLimit+1)); w.Code != 413 {
		t.Fatal(w.Code)
	}
	if w := request(h, "GET", "/v2/library/search?q=empty", "Bearer reader", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatal(w.Code, w.Body)
	}
	if w := request(h, "GET", "/v2/library/search?q=error", "Bearer reader", ""); w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
}

func TestAnonymousDownload(t *testing.T) {
	h := New(nil, stub{})
	w := request(h, "GET", "/s/live", "", "")
	typ, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
	if w.Code != 200 || w.Body.String() != "<html>" || err != nil || typ != "attachment" || params["filename"] != "共享.html" ||
		w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download %d %v %v", w.Code, w.Header(), err)
	}
	if w := request(h, "GET", "/s/expired", "", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
}
