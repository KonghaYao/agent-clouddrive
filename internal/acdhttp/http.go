// Package acdhttp exposes the ACD V2 REST surface. It is a thin, strict
// adapter over Core: no product concepts and no SQL.
package acdhttp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
)

const (
	smallBody = 1 << 20
	writeBody = 24 << 20
)

type Server struct {
	store *core.Store
	auth  *acdauth.Authenticator
	log   *slog.Logger
	mcp   http.Handler
}

func New(store *core.Store, auth *acdauth.Authenticator, logger *slog.Logger, mcp http.Handler) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{store: store, auth: auth, log: logger, mcp: mcp}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.store.Ready(ctx); err != nil {
			problem(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("GET /s/{token}", s.readShared)
	mux.HandleFunc("POST /v2/spaces", s.protected(s.createSpace))
	mux.HandleFunc("GET /v2/spaces", s.protected(s.listSpaces))
	mux.HandleFunc("GET /v2/spaces/{space}", s.protected(s.getSpace))
	mux.HandleFunc("GET /v2/spaces/{space}/entries", s.protected(s.listEntries))
	mux.HandleFunc("GET /v2/spaces/{space}/resolve", s.protected(s.resolveEntry))
	mux.HandleFunc("POST /v2/spaces/{space}/folders", s.protected(s.createFolder))
	mux.HandleFunc("PATCH /v2/spaces/{space}/folders/{id}", s.protected(s.moveFolder))
	mux.HandleFunc("DELETE /v2/spaces/{space}/folders/{id}", s.protected(s.deleteFolder))
	mux.HandleFunc("POST /v2/spaces/{space}/writes", s.protected(s.writeFile))
	mux.HandleFunc("GET /v2/spaces/{space}/files/{id}", s.protected(s.getFile))
	mux.HandleFunc("PATCH /v2/spaces/{space}/files/{id}", s.protected(s.patchFile))
	mux.HandleFunc("DELETE /v2/spaces/{space}/files/{id}", s.protected(s.deleteFile))
	mux.HandleFunc("GET /v2/spaces/{space}/files/{id}/versions", s.protected(s.listVersions))
	mux.HandleFunc("GET /v2/spaces/{space}/versions/{id}", s.protected(s.getVersion))
	mux.HandleFunc("GET /v2/spaces/{space}/versions/{id}/content", s.protected(s.readVersion))
	mux.HandleFunc("GET /v2/spaces/{space}/search", s.protected(s.search))
	mux.HandleFunc("POST /v2/spaces/{space}/shares", s.protected(s.createShare))
	mux.HandleFunc("GET /v2/spaces/{space}/shares", s.protected(s.listShares))
	mux.HandleFunc("DELETE /v2/spaces/{space}/shares/{id}", s.protected(s.revokeShare))
	mux.HandleFunc("GET /v2/spaces/{space}/grants", s.protected(s.listGrants))
	mux.HandleFunc("PUT /v2/spaces/{space}/grants/{actor}", s.protected(s.setGrant))
	mux.HandleFunc("DELETE /v2/spaces/{space}/grants/{actor}", s.protected(s.revokeGrant))
	if s.mcp != nil {
		mux.Handle("/mcp", s.mcp)
	}
	return s.recover(s.requestID(s.logRequests(securityHeaders(mux))))
}

func (s *Server) protected(fn func(http.ResponseWriter, *http.Request, core.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := acdauth.Bearer(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			problem(w, r, core.ErrUnauthorized)
			return
		}
		principal, ok := s.auth.Authenticate(token)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			problem(w, r, core.ErrUnauthorized)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), principalKey{}, principal))
		fn(w, r, principal)
	}
}

type principalKey struct{}

func principalFrom(r *http.Request) core.Principal {
	p, _ := r.Context().Value(principalKey{}).(core.Principal)
	return p
}

func (s *Server) createSpace(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.SpaceInput
	if err := decodeJSON(w, r, &in, smallBody); err != nil {
		problem(w, r, err)
		return
	}
	space, err := s.store.CreateSpace(r.Context(), p, in)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, space)
}

func (s *Server) listSpaces(w http.ResponseWriter, r *http.Request, p core.Principal) {
	spaces, err := s.store.ListSpaces(r.Context(), p)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": spaces})
}

func (s *Server) getSpace(w http.ResponseWriter, r *http.Request, p core.Principal) {
	space, err := s.store.GetSpace(r.Context(), p, r.PathValue("space"))
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, space)
}

func (s *Server) listEntries(w http.ResponseWriter, r *http.Request, p core.Principal) {
	limit, err := parseLimit(r)
	if err != nil {
		problem(w, r, err)
		return
	}
	page, err := s.store.ListEntries(r.Context(), p, r.PathValue("space"), r.URL.Query().Get("parent_id"), core.ListOptions{
		Cursor: r.URL.Query().Get("cursor"), Limit: limit,
	})
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) resolveEntry(w http.ResponseWriter, r *http.Request, p core.Principal) {
	entry, err := s.store.ResolveEntry(r.Context(), p, r.PathValue("space"), r.URL.Query().Get("path"))
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (s *Server) createFolder(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.FolderInput
	if err := decodeJSON(w, r, &in, smallBody); err != nil {
		problem(w, r, err)
		return
	}
	entry, err := s.store.CreateFolder(r.Context(), p, r.PathValue("space"), in)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

func (s *Server) moveFolder(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.FolderPatch
	if err := decodeJSON(w, r, &in, smallBody); err != nil {
		problem(w, r, err)
		return
	}
	entry, err := s.store.MoveFolder(r.Context(), p, r.PathValue("space"), r.PathValue("id"), in)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (s *Server) deleteFolder(w http.ResponseWriter, r *http.Request, p core.Principal) {
	revision, err := parseRevision(r)
	if err != nil {
		problem(w, r, err)
		return
	}
	if err := s.store.DeleteFolder(r.Context(), p, r.PathValue("space"), r.PathValue("id"), revision); err != nil {
		problem(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type writeRequest struct {
	RequestID     string              `json:"request_id"`
	Path          string              `json:"path,omitempty"`
	FileID        string              `json:"file_id,omitempty"`
	BaseVersion   string              `json:"base_version,omitempty"`
	DataBase64    *string             `json:"data_base64,omitempty"`
	SourceVersion *core.SourceVersion `json:"source_version,omitempty"`
	TTLSeconds    *int64              `json:"ttl_seconds,omitempty"`
	ExpiresAt     *time.Time          `json:"expires_at,omitempty"`
	Metadata      map[string]any      `json:"metadata,omitempty"`
}

func (s *Server) writeFile(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var req writeRequest
	if err := decodeJSON(w, r, &req, writeBody); err != nil {
		problem(w, r, err)
		return
	}
	var data []byte
	if req.DataBase64 != nil {
		var err error
		data, err = base64.StdEncoding.DecodeString(*req.DataBase64)
		if err != nil {
			problem(w, r, invalidf("data_base64 is not valid base64"))
			return
		}
		if len(data) > core.MaxBytes {
			problem(w, r, core.ErrTooLarge)
			return
		}
	}
	out, err := s.store.Write(r.Context(), p, r.PathValue("space"), core.WriteInput{
		RequestID: req.RequestID, Path: req.Path, FileID: req.FileID, BaseVersion: req.BaseVersion,
		Data: data, HasData: req.DataBase64 != nil, Source: req.SourceVersion,
		TTLSeconds: req.TTLSeconds, ExpiresAt: req.ExpiresAt, Metadata: req.Metadata,
	})
	if err != nil {
		problem(w, r, err)
		return
	}
	status := http.StatusOK
	if req.FileID == "" {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

func (s *Server) getFile(w http.ResponseWriter, r *http.Request, p core.Principal) {
	file, err := s.store.GetFile(r.Context(), p, r.PathValue("space"), r.PathValue("id"))
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, file)
}

type filePatchRequest struct {
	Revision    *int64          `json:"revision"`
	Path        *string         `json:"path,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	ExpiresAt   json.RawMessage `json:"expires_at,omitempty"`
	ClearExpiry bool            `json:"clear_expiry,omitempty"`
}

func (s *Server) patchFile(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var req filePatchRequest
	if err := decodeJSON(w, r, &req, smallBody); err != nil {
		problem(w, r, err)
		return
	}
	if req.Revision == nil || *req.Revision <= 0 {
		problem(w, r, invalidf("revision is required"))
		return
	}
	patch := core.FilePatch{Revision: *req.Revision, Path: req.Path, ClearExpiry: req.ClearExpiry}
	if req.Metadata != nil {
		var metadata map[string]any
		if err := json.Unmarshal(req.Metadata, &metadata); err != nil || metadata == nil {
			problem(w, r, invalidf("metadata must be a JSON object"))
			return
		}
		patch.Metadata = req.Metadata
	}
	if req.ExpiresAt != nil {
		if string(req.ExpiresAt) == "null" {
			patch.ClearExpiry = true
		} else {
			var expires time.Time
			if err := json.Unmarshal(req.ExpiresAt, &expires); err != nil {
				problem(w, r, invalidf("expires_at must be RFC3339 or null"))
				return
			}
			patch.ExpiresAt = &expires
		}
	}
	if patch.ExpiresAt != nil && patch.ClearExpiry {
		problem(w, r, invalidf("expires_at and clear_expiry are mutually exclusive"))
		return
	}
	file, err := s.store.PatchFile(r.Context(), p, r.PathValue("space"), r.PathValue("id"), patch)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, file)
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request, p core.Principal) {
	revision, err := parseRevision(r)
	if err != nil {
		problem(w, r, err)
		return
	}
	if err := s.store.DeleteFile(r.Context(), p, r.PathValue("space"), r.PathValue("id"), revision); err != nil {
		problem(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listVersions(w http.ResponseWriter, r *http.Request, p core.Principal) {
	limit, err := parseLimit(r)
	if err != nil {
		problem(w, r, err)
		return
	}
	page, err := s.store.ListVersions(r.Context(), p, r.PathValue("space"), r.PathValue("id"), core.ListOptions{
		Cursor: r.URL.Query().Get("cursor"), Limit: limit,
	})
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) getVersion(w http.ResponseWriter, r *http.Request, p core.Principal) {
	version, _, err := s.store.ReadVersion(r.Context(), p, r.PathValue("space"), r.PathValue("id"))
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, version)
}

func (s *Server) readVersion(w http.ResponseWriter, r *http.Request, p core.Principal) {
	spaceID := r.PathValue("space")
	version, data, err := s.store.ReadVersion(r.Context(), p, spaceID, r.PathValue("id"))
	if err != nil {
		problem(w, r, err)
		return
	}
	file, err := s.store.GetFile(r.Context(), p, spaceID, version.FileID)
	if err != nil {
		problem(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("ETag", `"`+version.Hash+`"`)
	w.Header().Set("Content-Disposition", attachment(file.Name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, p core.Principal) {
	limit, err := parseLimit(r)
	if err != nil {
		problem(w, r, err)
		return
	}
	var metadata map[string]any
	if raw := r.URL.Query().Get("metadata"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil || metadata == nil {
			problem(w, r, invalidf("metadata must be a JSON object"))
			return
		}
	}
	page, err := s.store.Search(r.Context(), p, r.PathValue("space"), core.SearchInput{
		Query: r.URL.Query().Get("q"), Prefix: r.URL.Query().Get("prefix"),
		Metadata: metadata, Cursor: r.URL.Query().Get("cursor"), Limit: limit,
	})
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) createShare(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var in core.ShareInput
	if err := decodeJSON(w, r, &in, smallBody); err != nil {
		problem(w, r, err)
		return
	}
	share, err := s.store.CreateShare(r.Context(), p, r.PathValue("space"), in)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, share)
}

func (s *Server) listShares(w http.ResponseWriter, r *http.Request, p core.Principal) {
	shares, err := s.store.ListShares(r.Context(), p, r.PathValue("space"))
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shares": shares})
}

func (s *Server) revokeShare(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if err := s.store.RevokeShare(r.Context(), p, r.PathValue("space"), r.PathValue("id")); err != nil {
		problem(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listGrants(w http.ResponseWriter, r *http.Request, p core.Principal) {
	grants, err := s.store.ListGrantsAs(r.Context(), p, r.PathValue("space"))
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

type grantRequest struct {
	Role core.Role `json:"role"`
}

func (s *Server) setGrant(w http.ResponseWriter, r *http.Request, p core.Principal) {
	var req grantRequest
	if err := decodeJSON(w, r, &req, smallBody); err != nil {
		problem(w, r, err)
		return
	}
	grant, err := s.store.GrantAs(r.Context(), p, r.PathValue("space"), r.PathValue("actor"), req.Role)
	if err != nil {
		problem(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, grant)
}

func (s *Server) revokeGrant(w http.ResponseWriter, r *http.Request, p core.Principal) {
	if err := s.store.RevokeGrantAs(r.Context(), p, r.PathValue("space"), r.PathValue("actor")); err != nil {
		problem(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) readShared(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.ReadShared(r.Context(), r.PathValue("token"))
	if err != nil {
		problem(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(out.Data)))
	w.Header().Set("Content-Disposition", attachment(out.Name))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out.Data)
}

func attachment(name string) string {
	if name == "" {
		name = "download"
	}
	value := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if value == "" {
		return `attachment; filename="download"`
	}
	return value
}

func parseLimit(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, invalidf("limit must be an integer")
	}
	return value, nil
}

func parseRevision(r *http.Request) (int64, error) {
	raw := r.URL.Query().Get("revision")
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, invalidf("revision query parameter is required")
	}
	return value, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
}

func problem(w http.ResponseWriter, r *http.Request, err error) {
	err = core.NormalizeError(err)
	status := http.StatusInternalServerError
	switch core.Code(err) {
	case core.ErrInvalid.Code:
		status = http.StatusBadRequest
	case core.ErrUnauthorized.Code:
		status = http.StatusUnauthorized
	case core.ErrForbidden.Code:
		status = http.StatusForbidden
	case core.ErrNotFound.Code:
		status = http.StatusNotFound
	case core.ErrVersionConflict.Code, core.ErrRequestConflict.Code, core.ErrPathConflict.Code:
		status = http.StatusConflict
	case core.ErrTooLarge.Code:
		status = http.StatusRequestEntityTooLarge
	case core.ErrTemporary.Code:
		status = http.StatusServiceUnavailable
	}
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	if status >= 500 {
		slog.Default().Error("request failed", "request_id", requestID(r), "code", core.Code(err), "error", err)
	}
	writeJSON(w, status, map[string]string{
		"error":      core.Code(err),
		"message":    core.Message(err),
		"request_id": requestID(r),
	})
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", core.ErrInvalid, fmt.Sprintf(format, args...))
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return core.ErrTooLarge
		}
		return invalidf("request body is invalid JSON")
	}
	// encoding/json silently replaces invalid UTF-8 with U+FFFD. Reject the raw
	// bytes before decoding so malformed paths and names are never normalized
	// into a different, valid-looking value.
	if !utf8.Valid(body) {
		return invalidf("request body is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidf("request body is invalid JSON")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return invalidf("request body must contain one JSON value")
	}
	return nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		path := r.URL.Path
		if strings.HasPrefix(path, "/s/") {
			path = "/s/[redacted]"
		}
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		s.log.Info("http",
			"request_id", requestID(r),
			"method", r.Method,
			"path", path,
			"status", status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic", "request_id", requestID(r), "panic", fmt.Sprint(v))
				if r.Header.Get("Connection") != "close" {
					problem(w, r, core.ErrTemporary)
				}
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type requestIDKey struct{}

func requestID(r *http.Request) string {
	if id, _ := r.Context().Value(requestIDKey{}).(string); id != "" {
		return id
	}
	return ""
}

func (s *Server) requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			var raw [16]byte
			if _, err := rand.Read(raw[:]); err == nil {
				id = hex.EncodeToString(raw[:])
			} else {
				id = strconv.FormatInt(time.Now().UnixNano(), 16)
			}
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

func validRequestID(id string) bool {
	return id != "" && len(id) <= 128 && strings.IndexFunc(id, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) == -1
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/v2/") || strings.HasPrefix(r.URL.Path, "/s/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
