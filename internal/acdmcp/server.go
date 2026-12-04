// Package acdmcp exposes Core through stateless Streamable HTTP MCP tools.
package acdmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type actorKey struct{}

func Handler(store *core.Store, auth *acdauth.Authenticator, logger *slog.Logger) http.Handler {
	_ = logger
	srv := mcp.NewServer(&mcp.Implementation{Name: "agent-clouddrive", Version: "2.0.1"}, nil)
	registerTools(srv, store)
	srv.AddReceivingMiddleware(normalizeToolErrors)
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 8 << 20})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := acdauth.Bearer(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		principal, ok := auth.Authenticate(token)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			writeRPCError(w, http.StatusBadRequest, "request body could not be read")
			return
		}
		// The MCP SDK decodes JSON without rejecting invalid UTF-8, which would
		// turn malformed argument bytes into U+FFFD. Validate the raw body first
		// and fail as a JSON-RPC parse error.
		if !utf8.Valid(body) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"request body is not valid UTF-8"}}`))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		stream.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, principal)))
	})
}

func writeRPCError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      nil,
		"error":   map[string]any{"code": -32700, "message": message},
	})
}

// normalizeToolErrors makes every tool error a machine-readable
// {"code","message"} object. The SDK reports schema validation failures as
// plain text through CallToolResult.SetError; domain errors already carry the
// JSON payload and are left untouched.
func normalizeToolErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if err != nil || method != "tools/call" {
			return result, err
		}
		res, ok := result.(*mcp.CallToolResult)
		if !ok || res == nil || !res.IsError {
			return result, err
		}
		for _, content := range res.Content {
			text, ok := content.(*mcp.TextContent)
			if !ok || isErrorPayload(text.Text) {
				continue
			}
			normalized, _ := json.Marshal(map[string]string{"code": "invalid_input", "message": text.Text})
			text.Text = string(normalized)
		}
		return res, nil
	}
}

func isErrorPayload(text string) bool {
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		return false
	}
	code, ok := payload["code"].(string)
	if !ok || code == "" {
		return false
	}
	message, ok := payload["message"].(string)
	return ok && message != ""
}

func registerTools(srv *mcp.Server, store *core.Store) {
	mcp.AddTool(srv, &mcp.Tool{Name: "space_list",
		Description: "List spaces visible to the authenticated identity."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			out, err := store.ListSpaces(ctx, actor(ctx))
			return toolResult(map[string]any{"spaces": out}, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "space_get",
		Description: "Get one space by id."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in spaceIn) (*mcp.CallToolResult, any, error) {
			out, err := store.GetSpace(ctx, actor(ctx), in.SpaceID)
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "entry_list",
		Description: "List a folder's entries with stable ids. Omit parent_id for the root."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in entryListIn) (*mcp.CallToolResult, any, error) {
			out, err := store.ListEntries(ctx, actor(ctx), in.SpaceID, in.ParentID, core.ListOptions{Cursor: in.Cursor, Limit: in.Limit})
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "entry_resolve",
		Description: "Resolve an absolute path to an entry. Equivalent Unicode paths are normalized."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in resolveIn) (*mcp.CallToolResult, any, error) {
			out, err := store.ResolveEntry(ctx, actor(ctx), in.SpaceID, in.Path)
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "folder_create",
		Description: "Create an empty folder in a free space."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in folderCreateIn) (*mcp.CallToolResult, any, error) {
			out, err := store.CreateFolder(ctx, actor(ctx), in.SpaceID, core.FolderInput{Path: in.Path})
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "folder_move",
		Description: "Move or rename a folder in a free space using a revision precondition."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in folderMoveIn) (*mcp.CallToolResult, any, error) {
			out, err := store.MoveFolder(ctx, actor(ctx), in.SpaceID, in.FolderID, core.FolderPatch{Revision: in.Revision, Path: in.Path})
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "folder_delete",
		Description: "Delete an empty folder in a free space using a revision precondition."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in folderDeleteIn) (*mcp.CallToolResult, any, error) {
			if err := store.DeleteFolder(ctx, actor(ctx), in.SpaceID, in.FolderID, in.Revision); err != nil {
				return errorResult(err)
			}
			return toolResult(map[string]bool{"deleted": true}, nil)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "file_write",
		Description: "Create a file by path (create-only) or append a version by file_id + base_version. Provide text or a source_version; max inline text 1 MiB."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileWriteIn) (*mcp.CallToolResult, any, error) {
			var data []byte
			hasData := in.Text != nil
			if hasData {
				if len(*in.Text) > core.MaxMCPText {
					return errorResult(fmt.Errorf("%w: inline text exceeds 1 MiB; use HTTP", core.ErrTooLarge))
				}
				data = []byte(*in.Text)
			}
			var source *core.SourceVersion
			if in.SourceSpaceID != "" || in.SourceVersionID != "" {
				source = &core.SourceVersion{SpaceID: in.SourceSpaceID, VersionID: in.SourceVersionID}
			}
			out, err := store.Write(ctx, actor(ctx), in.SpaceID, core.WriteInput{
				RequestID: in.RequestID, Path: in.Path, FileID: in.FileID, BaseVersion: in.BaseVersion,
				Data: data, HasData: hasData, Source: source, TTLSeconds: in.TTLSeconds, Metadata: in.Metadata,
			})
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "file_get",
		Description: "Get a live file's current head, metadata and revision."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileIn) (*mcp.CallToolResult, any, error) {
			out, err := store.GetFile(ctx, actor(ctx), in.SpaceID, in.FileID)
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "file_update",
		Description: "Move, rename, update metadata or expiry, or soft-delete a file using a revision precondition."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileUpdateIn) (*mcp.CallToolResult, any, error) {
			if in.Deleted {
				if in.Path != nil || in.Metadata != nil || in.ExpiresAt != nil || in.ClearExpiry {
					return errorResult(fmt.Errorf("%w: deleted cannot be combined with other updates", core.ErrInvalid))
				}
				if err := store.DeleteFile(ctx, actor(ctx), in.SpaceID, in.FileID, in.Revision); err != nil {
					return errorResult(err)
				}
				return toolResult(map[string]bool{"deleted": true}, nil)
			}
			patch := core.FilePatch{Revision: in.Revision, Path: in.Path, ExpiresAt: in.ExpiresAt, ClearExpiry: in.ClearExpiry}
			if in.Metadata != nil {
				raw, err := json.Marshal(in.Metadata)
				if err != nil {
					return errorResult(fmt.Errorf("%w: metadata is invalid", core.ErrInvalid))
				}
				patch.Metadata = raw
			}
			out, err := store.PatchFile(ctx, actor(ctx), in.SpaceID, in.FileID, patch)
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "file_delete",
		Description: "Soft-delete a file using a revision precondition. History and shares stop resolving."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileDeleteIn) (*mcp.CallToolResult, any, error) {
			if err := store.DeleteFile(ctx, actor(ctx), in.SpaceID, in.FileID, in.Revision); err != nil {
				return errorResult(err)
			}
			return toolResult(map[string]bool{"deleted": true}, nil)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "version_list",
		Description: "List immutable versions of a live file, newest first."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in versionListIn) (*mcp.CallToolResult, any, error) {
			out, err := store.ListVersions(ctx, actor(ctx), in.SpaceID, in.FileID, core.ListOptions{Cursor: in.Cursor, Limit: in.Limit})
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "version_read",
		Description: "Read a UTF-8 version body (max 1 MiB). Binary or larger content returns an error directing the caller to HTTP."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in versionReadIn) (*mcp.CallToolResult, any, error) {
			version, data, err := store.ReadVersion(ctx, actor(ctx), in.SpaceID, in.VersionID)
			if err != nil {
				return errorResult(err)
			}
			if len(data) > core.MaxMCPText || !utf8.Valid(data) || containsNUL(data) {
				return errorResult(fmt.Errorf("%w: binary or large content must be read over HTTP", core.ErrInvalid))
			}
			return toolResult(map[string]any{"version": version, "text": string(data)}, nil)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "file_search",
		Description: "Search current visible versions by name, path or extracted text; supports directory prefix and exact metadata filters. At least one of query, prefix or metadata is required."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
			out, err := store.Search(ctx, actor(ctx), in.SpaceID, core.SearchInput{
				Query: in.Query, Prefix: in.Prefix, Metadata: in.Metadata, Cursor: in.Cursor, Limit: in.Limit,
			})
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "grant_list",
		Description: "List a space's grants. Owner only."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in spaceIn) (*mcp.CallToolResult, any, error) {
			out, err := store.ListGrantsAs(ctx, actor(ctx), in.SpaceID)
			return toolResult(map[string]any{"grants": out}, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "grant_set",
		Description: "Create or replace a space grant. Owner only; the last owner cannot be demoted."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in grantSetIn) (*mcp.CallToolResult, any, error) {
			out, err := store.GrantAs(ctx, actor(ctx), in.SpaceID, in.ActorID, in.Role)
			return toolResult(out, err)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "grant_revoke",
		Description: "Remove a space grant. Owner only; the last owner cannot be removed."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in grantRevokeIn) (*mcp.CallToolResult, any, error) {
			if err := store.RevokeGrantAs(ctx, actor(ctx), in.SpaceID, in.ActorID); err != nil {
				return errorResult(err)
			}
			return toolResult(map[string]bool{"revoked": true}, nil)
		})
}

func actor(ctx context.Context) core.Principal {
	p, _ := ctx.Value(actorKey{}).(core.Principal)
	return p
}

func toolResult(out any, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return errorResult(err)
	}
	return nil, out, nil
}

func errorResult(err error) (*mcp.CallToolResult, any, error) {
	err = core.NormalizeError(err)
	b, _ := json.Marshal(map[string]string{"code": core.Code(err), "message": core.Message(err)})
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
	}, nil, nil
}

func containsNUL(b []byte) bool {
	return bytes.IndexByte(b, 0) >= 0
}

type spaceIn struct {
	SpaceID string `json:"space_id" jsonschema:"space id"`
}

type entryListIn struct {
	SpaceID  string `json:"space_id"`
	ParentID string `json:"parent_id,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

type resolveIn struct {
	SpaceID string `json:"space_id"`
	Path    string `json:"path"`
}

type folderCreateIn struct {
	SpaceID string `json:"space_id"`
	Path    string `json:"path"`
}

type folderMoveIn struct {
	SpaceID  string `json:"space_id"`
	FolderID string `json:"folder_id"`
	Revision int64  `json:"revision"`
	Path     string `json:"path"`
}

type folderDeleteIn struct {
	SpaceID  string `json:"space_id"`
	FolderID string `json:"folder_id"`
	Revision int64  `json:"revision"`
}

type fileWriteIn struct {
	SpaceID         string         `json:"space_id"`
	RequestID       string         `json:"request_id"`
	Path            string         `json:"path,omitempty"`
	FileID          string         `json:"file_id,omitempty"`
	BaseVersion     string         `json:"base_version,omitempty"`
	Text            *string        `json:"text,omitempty"`
	SourceSpaceID   string         `json:"source_space_id,omitempty"`
	SourceVersionID string         `json:"source_version_id,omitempty"`
	TTLSeconds      *int64         `json:"ttl_seconds,omitempty"`
	Metadata        map[string]any `json:"metadata,omitempty"`
}

type fileIn struct {
	SpaceID string `json:"space_id"`
	FileID  string `json:"file_id"`
}

type fileUpdateIn struct {
	SpaceID     string         `json:"space_id"`
	FileID      string         `json:"file_id"`
	Revision    int64          `json:"revision"`
	Path        *string        `json:"path,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	ExpiresAt   *time.Time     `json:"expires_at,omitempty"`
	ClearExpiry bool           `json:"clear_expiry,omitempty"`
	Deleted     bool           `json:"deleted,omitempty"`
}

type fileDeleteIn struct {
	SpaceID  string `json:"space_id"`
	FileID   string `json:"file_id"`
	Revision int64  `json:"revision"`
}

type versionListIn struct {
	SpaceID string `json:"space_id"`
	FileID  string `json:"file_id"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type versionReadIn struct {
	SpaceID   string `json:"space_id"`
	VersionID string `json:"version_id"`
}

type searchIn struct {
	SpaceID  string         `json:"space_id"`
	Query    string         `json:"query,omitempty"`
	Prefix   string         `json:"prefix,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Cursor   string         `json:"cursor,omitempty"`
	Limit    int            `json:"limit,omitempty"`
}

type grantSetIn struct {
	SpaceID string    `json:"space_id"`
	ActorID string    `json:"actor_id"`
	Role    core.Role `json:"role"`
}

type grantRevokeIn struct {
	SpaceID string `json:"space_id"`
	ActorID string `json:"actor_id"`
}
