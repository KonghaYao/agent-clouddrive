// Package libraryhttp exposes the standalone Library service over HTTP.
package libraryhttp

import (
	"errors"
	"maps"
	"net/http"
	"path"
	"strings"

	"github.com/agentclouddrive/agent-clouddrive/core"
)

const (
	metadataLimit = 1 << 20
	uploadLimit   = (core.MaxBytes+2)/3*4 + metadataLimit
)

func problem(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, core.ErrInvalid):
		failure(w, 400, "invalid_input")
	case errors.Is(err, core.ErrForbidden):
		failure(w, 403, "forbidden")
	case errors.Is(err, core.ErrNotFound):
		failure(w, 404, "not_found")
	case errors.Is(err, core.ErrConflict):
		failure(w, 409, "conflict")
	default:
		failure(w, 500, "internal_error")
	}
}

func result(w http.ResponseWriter, v any, err error) {
	if err != nil {
		problem(w, err)
		return
	}
	if v == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	jsonResponse(w, 200, v)
}

type action func(http.ResponseWriter, *http.Request, core.Actor)

// New snapshots the token map. An empty map disables authenticated access.
func New(auth map[string]core.Actor, store core.Service) http.Handler {
	auth = maps.Clone(auth)
	mux := http.NewServeMux()
	private := func(pattern string, fn action) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			a, ok := authenticate(r, auth)
			if !ok || strings.TrimSpace(a.ID) == "" || strings.TrimSpace(a.Space) == "" {
				w.Header().Set("WWW-Authenticate", "Bearer")
				failure(w, 401, "unauthorized")
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !a.Write {
				problem(w, core.ErrForbidden)
				return
			}
			fn(w, r, a)
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /s/{token}", func(w http.ResponseWriter, r *http.Request) {
		meta, data, err := store.ReadShare(r.Context(), r.PathValue("token"))
		if err != nil {
			problem(w, err)
			return
		}
		download(w, meta.Name, data)
	})
	private("POST /v2/artifacts", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		in, ok := decode[core.ArtifactInput](w, r, uploadLimit)
		if !ok {
			return
		}
		if len(in.Data) > core.MaxBytes {
			failure(w, 413, "payload_too_large")
			return
		}
		if in.Data == nil {
			problem(w, core.ErrInvalid)
			return
		}
		out, err := store.CreateArtifact(r.Context(), a, in)
		result(w, out, err)
	})
	private("GET /v2/artifacts", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		q := r.URL.Query()
		out, err := store.ListArtifacts(r.Context(), a, q.Get("session"), q.Get("task"))
		if out == nil {
			out = []core.Artifact{}
		}
		result(w, out, err)
	})
	private("GET /v2/artifacts/{id}", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		meta, data, err := store.ReadArtifact(r.Context(), a, r.PathValue("id"))
		if err != nil {
			problem(w, err)
			return
		}
		download(w, meta.Name, data)
	})
	private("POST /v2/artifacts/{id}/shares", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		in, ok := decode[struct {
			TTL int64 `json:"ttl_seconds"`
		}](w, r, metadataLimit)
		if !ok {
			return
		}
		out, err := store.CreateShare(r.Context(), a, r.PathValue("id"), in.TTL)
		result(w, out, err)
	})
	private("DELETE /v2/shares/{token}", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		result(w, nil, store.RevokeShare(r.Context(), a, r.PathValue("token")))
	})
	private("PUT /v2/library", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		in, ok := decode[struct {
			Folders []string `json:"folders"`
		}](w, r, metadataLimit)
		if !ok {
			return
		}
		result(w, nil, store.InitLibrary(r.Context(), a, in.Folders))
	})
	private("GET /v2/library", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		tree, err := store.Tree(r.Context(), a)
		result(w, tree, err)
	})
	private("POST /v2/library/files", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		in, ok := decode[core.WriteInput](w, r, uploadLimit)
		if !ok {
			return
		}
		if len(in.Data) > core.MaxBytes {
			failure(w, 413, "payload_too_large")
			return
		}
		if (in.Data == nil) == (in.ArtifactID == "") {
			problem(w, core.ErrInvalid)
			return
		}
		out, err := store.Write(r.Context(), a, in)
		result(w, out, err)
	})
	private("GET /v2/library/files/{id}/versions", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		out, err := store.History(r.Context(), a, r.PathValue("id"))
		result(w, out, err)
	})
	private("GET /v2/library/versions/{id}", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		meta, data, err := store.ReadVersion(r.Context(), a, r.PathValue("id"))
		if err != nil {
			problem(w, err)
			return
		}
		download(w, path.Base(meta.Path), data)
	})
	private("GET /v2/library/search", func(w http.ResponseWriter, r *http.Request, a core.Actor) {
		out, err := store.Search(r.Context(), a, r.URL.Query().Get("q"))
		if out == nil {
			out = []core.Version{}
		}
		result(w, out, err)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}
