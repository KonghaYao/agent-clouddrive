# ACD V2 MCP surface

The service exposes **stateless Streamable HTTP MCP** at `/mcp`. Every request
authenticates with the same static bearer tokens as REST, and every tool calls
the same `core.Store`; REST writes are immediately visible to MCP and vice
versa. There are no sessions, no product-specific tools and no hidden state.

## Initialize

```bash
curl -s http://127.0.0.1:8090/mcp \
  -H 'Authorization: Bearer alice-token-0123456789' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
      "protocolVersion": "2025-06-18",
      "capabilities": {},
      "clientInfo": {"name": "example", "version": "1.0"}
    }
  }'
```

Because the transport is stateless, follow-up requests do not need an
`Mcp-Session-Id`; send the bearer token on every request. List tools with
`tools/list` and call one with `tools/call`.

```bash
curl -s http://127.0.0.1:8090/mcp \
  -H 'Authorization: Bearer alice-token-0123456789' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'

curl -s http://127.0.0.1:8090/mcp \
  -H 'Authorization: Bearer alice-token-0123456789' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{
    "jsonrpc": "2.0",
    "id": 3,
    "method": "tools/call",
    "params": {"name": "entry_list", "arguments": {"space_id": "$SPACE"}}
  }'
```

Successes put the payload in `structuredContent` (the same JSON shapes as
[REST](openapi.yaml)). Failures set `isError: true` and place a JSON
`{"code","message"}` object in the first text content block. Codes are
`invalid_input`, `unauthorized`, `forbidden`, `not_found`, `version_conflict`,
`request_conflict`, `path_conflict`, `too_large`, `temporary_failure` and
`internal_error`.

## Tools

The server exposes 17 tools. Every tool is a thin adapter over `core.Store`;
space roles apply exactly as they do over REST.

### `space_list`

Arguments: none. Result: `{"spaces": Space[]}` — only spaces visible to the
caller.

### `space_get`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |

Result: `Space`.

### `entry_list`

| Argument | Type | Required | Meaning |
| --- | --- | --- | --- |
| `space_id` | string | yes | Space id |
| `parent_id` | string | no | Omit for the root |
| `cursor` | string | no | Opaque cursor |
| `limit` | integer | no | Page size; 0 or omitted = 50, maximum 200 |

Result: `{entries: Entry[], next_cursor?}`.

### `entry_resolve`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `path` | string | yes |

Result: `Entry`. Paths are normalized to UTF-8 NFC.

### `folder_create`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `path` | string | yes |

Result: `Entry` (kind `folder`). Free spaces only.

### `folder_move`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `folder_id` | string | yes |
| `revision` | integer | yes |
| `path` | string | yes |

Result: updated `Entry`. A stale revision returns `version_conflict`; a
same-name collision returns `path_conflict`.

### `folder_delete`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `folder_id` | string | yes |
| `revision` | integer | yes |

Result: `{"deleted": true}`. Only empty folders can be deleted.

### `file_write`

Create a file by path, or append a version to an existing file.

| Argument | Type | Required | Meaning |
| --- | --- | --- | --- |
| `space_id` | string | yes | Space id |
| `request_id` | string | yes | Idempotency key |
| `path` | string | for create | Create-only destination |
| `file_id` | string | for update | Existing file id |
| `base_version` | string | for update | Current head version id |
| `text` | string | one of text/source | UTF-8 content, at most 1 MiB |
| `source_space_id` | string | with source | Source space for a fixed-version copy |
| `source_version_id` | string | with source | Source version id |
| `ttl_seconds` | integer | no | File expiry |
| `metadata` | object | no | At most 16 KiB |

Result: `WriteResult` (`space_id`, `file_id`, `version_id`, `path`, `seq`,
`hash`, `size`).

Notes:

- Exactly one of `text` or `source_space_id` + `source_version_id` is required.
- A cross-space copy needs `reader` on the source and `writer` on the
  destination, and a destination path that does not exist.
- Replaying the same `request_id` with the same input returns the original
  result; different input returns `request_conflict`.

### `file_get`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `file_id` | string | yes |

Result: `File` including the current `head`.

### `file_update`

| Argument | Type | Required | Meaning |
| --- | --- | --- | --- |
| `space_id` | string | yes | Space id |
| `file_id` | string | yes | File id |
| `revision` | integer | yes | Optimistic precondition |
| `path` | string | no | Move or rename |
| `metadata` | object | no | Replaces the whole metadata object |
| `expires_at` | RFC 3339 string | no | Sets expiry; must be later than the current time |
| `clear_expiry` | boolean | no | Clears expiry |
| `deleted` | boolean | no | Soft-delete; cannot be combined with other updates |

Result: updated `File`, or `{"deleted": true}` when `deleted` is set.

### `file_delete`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `file_id` | string | yes |
| `revision` | integer | yes |

Result: `{"deleted": true}`. History and shares stop resolving; bytes await GC.

### `version_list`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `file_id` | string | yes |
| `cursor` | string | no |
| `limit` | integer | no |

Result: `{versions: Version[], next_cursor?}`, newest first. `limit` 0 or
omitted means 50; the maximum is 200.

### `version_read`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `version_id` | string | yes |

Result: `{"version": Version, "text": string}`. Only UTF-8 content of at most
1 MiB without NUL bytes is returned; otherwise the tool returns
`invalid_input` and directs the caller to
`GET /v2/spaces/{space}/versions/{id}/content`.

### `file_search`

| Argument | Type | Required | Meaning |
| --- | --- | --- | --- |
| `space_id` | string | yes | Space id |
| `query` | string | no | Name, path and extracted text |
| `prefix` | string | no | Folder path prefix |
| `metadata` | object | no | Exact-match filters |
| `cursor` | string | no | Opaque cursor |
| `limit` | integer | no | Page size; 0 or omitted = 50, maximum 200 |

Result: `{hits: SearchHit[], next_cursor?}`. Only the current head of live,
unexpired files is searched; superseded text never appears. At least one of
`query`, `prefix` or `metadata` is required; an unfiltered search returns
`invalid_input`.

### `grant_list`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |

Result: `{"grants": Grant[]}`. Owner only; readers and writers receive
`forbidden`, non-members and missing spaces receive `not_found`.

### `grant_set`

| Argument | Type | Required | Meaning |
| --- | --- | --- | --- |
| `space_id` | string | yes | Space id |
| `actor_id` | string | yes | Identity receiving the role |
| `role` | string | yes | `reader`, `writer` or `owner` |

Result: `Grant` (`actor_id`, `space_id`, `role`, `created_at`). Owner only.
Creates the grant when absent and replaces the role when present; `created_at`
is preserved. Demoting the last owner returns `path_conflict`.

### `grant_revoke`

| Argument | Type | Required |
| --- | --- | --- |
| `space_id` | string | yes |
| `actor_id` | string | yes |

Result: `{"revoked": true}`. Owner only; removing the last owner returns
`path_conflict`.

## Limits

- MCP request bodies are capped at 8 MiB. A larger request is rejected by the
  transport layer with HTTP 413 and a plain-text body.
- Tool-level errors are always a JSON `{"code","message"}` object in the first
  text content block, including schema validation errors.
- Inline `text` is capped at 1 MiB; use REST for binary or larger content.
- Extra unknown arguments are rejected by the tool schema.
- List `limit` defaults to 50 when omitted or 0 and may not exceed 200.
- Errors never include storage paths, SQL or driver details.
