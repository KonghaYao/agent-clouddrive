# Library Service HTTP API

These routes belong to the standalone Library executable. Run it at its own origin because the existing drive also uses `/v2`.

Every private request uses `Authorization: Bearer <token>`. The server maps the token to one space, author ID and read/write permission. Use a distinct space per project. Readers can see **all** live artifacts and Library versions in their space. Task and session labels only filter results. Writers can also initialize the template, publish versions and manage public links. Standalone tools can use artifacts without initializing a Library.

Use TLS when exposing the service. Suppress authorization headers, bodies, search queries and share paths in proxy logs. A share URL grants access to anyone holding it.

## Routes

Send a single JSON object with `Content-Type: application/json` for POST and PUT. Encode original bytes as standard padded base64 in `data`, using `""` for an empty file. The decoded limit is 16 MiB. The HTTP envelope allows the encoded size plus 1 MiB for metadata. Metadata-only endpoints allow 1 MiB. Success returns 200 except where indicated.

| Method and path | Input | Output |
| --- | --- | --- |
| GET `/healthz` | Public liveness probe | `{"status":"ok"}` |
| POST `/v2/artifacts` | `name`, `data`, optional `session`, `task`, `ttl_seconds` | Artifact |
| GET `/v2/artifacts` | Optional exact query filters `session`, `task` | Live Artifact array |
| GET `/v2/artifacts/{id}` | Artifact ID | Original download |
| POST `/v2/artifacts/{id}/shares` | Positive `ttl_seconds` | `token`, `expires` |
| GET `/s/{token}` | Public share token | Original download |
| DELETE `/v2/shares/{token}` | Share token plus writer authorization | 204 |
| PUT `/v2/library` | `folders` array of absolute paths | 204 |
| GET `/v2/library` | None | `folders` and `files` (current Versions) |
| POST `/v2/library/files` | `path`, `request_id`, exactly one of `artifact_id` or `data`, optional `base_version` | Version |
| GET `/v2/library/files/{id}/versions` | File ID | Version array |
| GET `/v2/library/versions/{id}` | Version ID | Original download |
| GET `/v2/library/search?q=...` | URL-encoded literal substring, up to 512 UTF-8 bytes | Matching current Versions |

Artifacts have `id`, `name`, `hash`, `author`, `session`, `task`, `created` and optional `expires`. TTL values are integer seconds up to 365 days. Zero or omitted artifact TTL keeps access open within the space. A share expires no later than its artifact. Keep its token to revoke it. Expiry removes access through that route and does not promise physical erasure. Downloads always use attachment disposition, including HTML.

Versions have `id`, `file_id`, `path`, `hash`, `author`, `created` and optional source `artifact_id`. Hashes are SHA-256 hex and timestamps use RFC 3339. Keep the version ID on a task for reproducible reads. An archived version survives artifact expiry. Search matches path and supported UTF-8 text, including Markdown. Binary files remain discoverable by path.

## Publish and revise a document

Set `BASE` to the service origin and `TOKEN` to a writer token. This example uses Bash and jq against a fresh space.

```bash
set -euo pipefail
api() { curl -fsS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$@"; }

api -X PUT "$BASE/v2/library" -d '{"folders":["/Research"]}'
artifact=$(api "$BASE/v2/artifacts" -d '{"name":"notes.md","task":"t1","data":"SGVsbG8=","ttl_seconds":3600}' | jq -r .id)
v1=$(api "$BASE/v2/library/files" -d "$(jq -n --arg id "$artifact" '{path:"/Research/notes.md",request_id:"archive-t1",artifact_id:$id}')" | jq -r .id)
api "$BASE/v2/library/files" -d "$(jq -n --arg id "$v1" '{path:"/Research/notes.md",request_id:"edit-t1",base_version:$id,data:"SGVsbG8gd29ybGQ="}')"
api "$BASE/v2/library/search?q=world"
api "$BASE/v2/library/versions/$v1"
```

The initial folder set is fixed. Nested folders include their parents. Repeating the same template succeeds. Check the tree and search before adding a file. Writes outside allowed folders fail. Omit `base_version` only when creating a path. To edit, supply the current version ID. Concurrent editors receiving 409 should fetch the latest version, reconcile changes and submit a fresh request ID. Reuse a request ID (up to 128 bytes per author and space) only for retries of the same Library write. Artifact creation and issuing shares have no such retry guarantee.

Application errors return `{"error":"code"}` with 400 for invalid input, 401 for missing or invalid credentials, 403 for insufficient privileges, 404 for unavailable resources, 409 for conflicts, 413 for oversized payloads, 415 for unsupported request media and 500 for unexpected failures.
