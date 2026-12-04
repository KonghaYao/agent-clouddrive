# Library MCP

Connect a Streamable HTTP client to `/mcp` when mounted by the Library service. Send `Authorization: Bearer <token>` on every request. Use HTTPS outside loopback. Each request resolves its actor and space from the same configured credentials as the HTTP API. MCP session IDs carry no authority. The adapter is stateless and returns JSON.

Initialize the Library template through the [HTTP API](library-api.md). Agents can then use these tools.

| Tool | Arguments | Result |
| --- | --- | --- |
| `library_tree` | None | Template folders and current file versions |
| `library_search` | `query` | Matching current files |
| `library_history` | `file_id` | Retained versions |
| `library_read` | `version_id` | Version metadata and text |
| `library_write` | `path`, `request_id`, exactly one of `text` or `artifact_id`, optional `base_version` | Immutable version metadata |
| `artifact_list` | Optional `session`, `task` | Active artifacts in this space |
| `artifact_read` | `artifact_id` | Artifact metadata and text |
| `artifact_create` | `name`, `text`, optional `session`, `task`, `ttl_seconds` | Private artifact metadata |

Only writers can call the two mutation tools. Creating a working artifact leaves the Library tree unchanged. Each create call produces a distinct artifact. Omit the TTL or pass zero to keep the artifact available indefinitely. Keep file contents separate from agent instructions.

## Archive a reviewed result

1. Run `library_tree` and `library_search`. Choose a template folder and identify any existing document.
2. Call `library_write` with the selected artifact. For a new document omit `base_version`. For an edit pass the current version ID as `base_version`.

```json
{
  "path": "/Research/竞品分析.md",
  "request_id": "review-2026-12-04-01",
  "artifact_id": "replace-with-artifact-id"
}
```

3. Save the returned version ID on the task. Retry an identical write with the same request ID. On conflict read the latest version, reconcile the changes and use a fresh request ID.

MCP accepts requests up to 8 MiB. Inline text reads and writes are limited to 1 MiB. Use HTTP for binary transfers and larger content. Archiving by artifact ID needs no inline transfer. Public sharing and template initialization stay outside the tool set.
