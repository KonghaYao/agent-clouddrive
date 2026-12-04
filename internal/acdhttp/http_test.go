package acdhttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
)

func testAuth(t *testing.T) (*acdauth.Authenticator, string) {
	t.Helper()
	const token = "test-token-0123456789"
	raw := fmt.Sprintf(`{"actors":[{"id":"alice","tokens":[%q],"create_space":true}]}`, token)
	path := filepath.Join(t.TempDir(), "actors.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := acdauth.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return auth, token
}

func TestInvalidUTF8RequestBodyRejected(t *testing.T) {
	auth, token := testAuth(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(New(nil, auth, logger, nil).Handler())
	t.Cleanup(srv.Close)

	spaceID := "0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		url  string
		body []byte
	}{
		{
			name: "space name",
			url:  srv.URL + "/v2/spaces",
			body: []byte("{\"request_id\":\"r1\",\"name\":\"bad\xff\",\"mode\":\"free\"}"),
		},
		{
			name: "file path",
			url:  srv.URL + "/v2/spaces/" + spaceID + "/writes",
			body: []byte("{\"request_id\":\"r1\",\"path\":\"/bad\xff\",\"data_base64\":\"\"}"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest("POST", tc.url, strings.NewReader(string(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, raw)
			}
			var problem struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(raw, &problem); err != nil {
				t.Fatalf("response is not JSON: %v %q", err, raw)
			}
			if problem.Error != "invalid_input" {
				t.Fatalf("error = %q, want invalid_input: %s", problem.Error, raw)
			}
		})
	}
}

func TestDecodeJSONUTF8AndLimits(t *testing.T) {
	// A legitimate U+FFFD character is valid UTF-8 and must not be rejected.
	var valid struct {
		Path string `json:"path"`
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader("{\"path\":\"/ok\uFFFD.md\"}"))
	rec := httptest.NewRecorder()
	if err := decodeJSON(rec, req, &valid, smallBody); err != nil {
		t.Fatalf("valid U+FFFD was rejected: %v", err)
	}
	if !strings.Contains(valid.Path, "\uFFFD") {
		t.Fatalf("U+FFFD was not preserved: %q", valid.Path)
	}

	decode := func(body string, dst any) error {
		t.Helper()
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		return decodeJSON(httptest.NewRecorder(), req, dst, smallBody)
	}

	var dst struct {
		Name string `json:"name"`
	}
	if err := decode(`{"name":"ok"}`, &dst); err != nil {
		t.Fatalf("valid body: %v", err)
	}
	if err := decode(`{"name":"ok","unknown":true}`, &dst); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown field = %v, want invalid_input", err)
	}
	if err := decode(`{"name":"ok"}{}`, &dst); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("trailing data = %v, want invalid_input", err)
	}
	if err := decode("{\"name\":\"bad\xff\"}", &dst); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("invalid UTF-8 = %v, want invalid_input", err)
	}

	req = httptest.NewRequest("POST", "/", strings.NewReader(strings.Repeat("a", 64)))
	if err := decodeJSON(httptest.NewRecorder(), req, &dst, 8); !errors.Is(err, core.ErrTooLarge) {
		t.Fatalf("oversize body = %v, want too_large", err)
	}
}
