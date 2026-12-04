# Agent CloudDrive V2 (ACD V2)

ACD V2 is a generic, product-agnostic content service. It exposes the same
`core.Store` through a REST surface under `/v2` and a stateless Streamable HTTP
MCP surface under `/mcp` in a **single process**. Spaces, folders, files,
immutable versions, shares, search, grants and lifecycle are the only concepts;
no project, board, session, task or agent model is built in.

The existing drive (`cmd/api`, `cmd/worker`, `cmd/maintenance`) is a separate
historical product and is intentionally untouched. Start the V2 service with
`cmd/acd` only.

## Contents

- [Quick start](#quick-start)
- [Actors and permissions](#actors-and-permissions)
- [Grant management](#grant-management)
- [Configuration](#configuration)
- [CLI](#cli)
- [Protocols](#protocols)
- [Deployment shape](#deployment-shape)
- [Operations](#operations)
- [Design and semantics](spec.md)

## Quick start

Prerequisites: Go 1.25+, PostgreSQL 17 with the `pg_trgm` extension available
(the migration creates it), and a writable blob directory.

```bash
export ACD_DATABASE_URL='postgres://acd:secret@127.0.0.1:5432/acd?sslmode=disable'
export ACD_BLOB_DIR="$PWD/data/blobs"
export ACD_ACTORS_FILE="$PWD/actors.json"
mkdir -p "$ACD_BLOB_DIR"

cat >actors.json <<'JSON'
{"actors":[
  {"id":"alice","tokens":["alice-token-0123456789"],"create_space":true},
  {"id":"bob","tokens":["bob-token-0123456789"],"create_space":false}
]}
JSON

go run ./cmd/acd migrate
go run ./cmd/acd space create --name "research" --mode free --actor alice
go run ./cmd/acd serve
```

The service listens on `127.0.0.1:8090` by default.

```bash
curl -s -X POST http://127.0.0.1:8090/v2/spaces \
  -H 'Authorization: Bearer alice-token-0123456789' \
  -H 'Content-Type: application/json' \
  -d '{"request_id":"r1","name":"notes","mode":"free"}'

curl -s http://127.0.0.1:8090/v2/spaces/$SPACE/writes \
  -H 'Authorization: Bearer alice-token-0123456789' \
  -H 'Content-Type: application/json' \
  -d '{"request_id":"w1","path":"/hello.md","data_base64":"aGVsbG8K"}'

curl -s "http://127.0.0.1:8090/v2/spaces/$SPACE/search?q=hello" \
  -H 'Authorization: Bearer alice-token-0123456789'
```

The full REST contract is in [openapi.yaml](openapi.yaml); MCP tools and
examples are in [mcp.md](mcp.md).

## Actors and permissions

`ACD_ACTORS_FILE` is a JSON document. Each actor has one or more bearer
`tokens` (plaintext, read at startup) or `token_sha256` digests. Tokens are
never logged or persisted. `create_space` is a service-level permission; space
roles (`reader`, `writer`, `owner`) are stored in the database.

```json
{
  "actors": [
    {"id": "ci", "token_sha256": ["<64 hex chars>"], "create_space": true},
    {"id": "agent-1", "tokens": ["a-long-random-token"], "create_space": false}
  ]
}
```

Rules:

- Creating a space requires `create_space`; the creator becomes its owner.
- Reading a space requires `reader`; writes and folder changes require
  `writer`; shares and grants require `owner`.
- A missing or unauthorized space returns `404 not_found`, never a distinct
  "forbidden space" signal.
- Cross-space copies require both `reader` on the source and `writer` on the
  destination. The destination response never reveals source paths, members or
  private metadata.

## Grant management

Space owners manage grants over REST or MCP:

```bash
# REST: list, create/replace, revoke (owner token required)
curl -s "$BASE/v2/spaces/$SPACE/grants" -H "Authorization: Bearer $OWNER"
curl -s -X PUT "$BASE/v2/spaces/$SPACE/grants/$BOB" \
  -H "Authorization: Bearer $OWNER" -H 'Content-Type: application/json' \
  -d '{"role":"reader"}'
curl -s -X DELETE "$BASE/v2/spaces/$SPACE/grants/$BOB" \
  -H "Authorization: Bearer $OWNER"
```

MCP exposes the same operations as `grant_list`, `grant_set` and
`grant_revoke`. All three are owner-only: readers and writers get
`403 forbidden`, while non-members and missing spaces get `404 not_found`.
Grant changes take effect immediately on both surfaces. The CLI (`acd grant` /
`acd revoke`) remains available for administrative use and bypasses the
principal check because it already requires database access.

Actor ids are opaque identifiers supplied by the authenticator. The server
validates their syntax but does not require the actor to be present in the
current `ACD_ACTORS_FILE`; a grant may be created before that identity appears.

A space must always retain at least one owner. Demoting or revoking the last
owner fails with `409 path_conflict`, including concurrent changes from two
owners.

## Configuration

| Variable | Required | Default | Meaning |
| --- | --- | --- | --- |
| `ACD_DATABASE_URL` | yes | – | PostgreSQL DSN. Run `acd migrate` first. |
| `ACD_BLOB_DIR` | no | `./data/blobs` | Persistent directory for SHA-256 addressed blobs. |
| `ACD_ACTORS_FILE` | for `serve` | – | Static bearer-token configuration. |
| `ACD_ADDR` | no | `127.0.0.1:8090` | Listen address for REST and MCP. |
| `ACD_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn` or `error`. |
| `ACD_SHUTDOWN_TIMEOUT` | no | `10s` | Graceful shutdown budget. |

Bodies are capped at 24 MiB on the wire and 16 MiB decoded; metadata is capped
at 16 KiB; MCP inline text is capped at 1 MiB. An oversized request body returns
`too_large`; an oversized metadata object is rejected as `invalid_input`.

## CLI

All commands read the same environment as `serve`.

| Command | Purpose |
| --- | --- |
| `acd migrate` | Apply embedded, versioned schema migrations. |
| `acd serve` | Run REST `/v2`, MCP `/mcp`, `/healthz` and `/readyz`. |
| `acd space create --name N --mode free\|fixed --actor A [--folder P ...]` | Create a space; fixed spaces take an explicit folder template. |
| `acd grant --space S --actor A --role reader\|writer\|owner` | Create or replace a grant. |
| `acd revoke --space S --actor A` | Remove a grant; the last owner cannot be removed. |
| `acd gc [--apply] [--grace 168h] [--limit 1000]` | Find (and optionally delete) blobs with no version reference. Dry-run is the default. |
| `acd reindex [--space S]` | Rebuild search documents from current heads. |
| `acd inspect` | Print counts for spaces, entries, versions, blobs and shares. |
| `acd verify [--space S] [--full]` | Re-hash stored content; `--full` checks all historical versions. |
| `acd migrate-library` | Convert prototype `acd_library` data (see below). |
| `acd version` | Print the binary version. |

## Protocols

- **REST**: bearer-authenticated `/v2`; `POST /s/{token}`-style public share
  downloads live at `GET /s/{token}` and need no bearer token.
- **MCP**: stateless Streamable HTTP at `/mcp`, authenticated with the same
  bearer tokens. Tools are listed in [mcp.md](mcp.md). Errors are returned as
  `isError: true` with a JSON `{code,message}` body; successes use
  `structuredContent`.
- **Probes**: `/healthz` is a process liveness check; `/readyz` also pings the
  database.

Both protocols call the same `core.Store`, so a file written over REST is
immediately visible to MCP readers and vice versa.

## Deployment shape

Run exactly one `cmd/acd` replica per database while GC and migration commands
are in use. SQLite-style local coordination is not used: all concurrency
control lives in PostgreSQL constraints, deferred unique constraints and
advisory locks, plus immutable blobs.

```text
            ┌──────────────────────────┐
 clients ──▶│ cmd/acd (REST + MCP)     │
            │  core.Store              │
            └───────┬─────────┬────────┘
                    │         │
          PostgreSQL 17     persistent volume
          (metadata,        (ACD_BLOB_DIR,
           grants, search,   immutable blobs)
           idempotency)
```

Requirements:

- **PostgreSQL 17**: durable metadata, grants, request replay, search index
  (`pg_trgm`). Back it up with `pg_dump`/PITR.
- **Persistent blob volume**: back it up together with the database. A database
  row without its blob is detected by `acd verify`; a blob without a version
  reference is reported by `acd gc` and only deleted with `--apply` after the
  grace period.
- **Single writer process**: `acd gc --apply`, `acd reindex` and
  `acd migrate-library` are administrative commands. Stop or drain writers
  before running them. GC refuses to delete blobs referenced by any version,
  including historical versions pinned by shares, and it refuses to run at all
  while `acd migrate-library` holds its advisory lock.
- **Health**: wire `/readyz` to the orchestrator readiness probe and `/healthz`
  to liveness. Send `SIGTERM`; the process drains for
  `ACD_SHUTDOWN_TIMEOUT`.

An example container build and Compose file are under
[`deploy/acd`](../../deploy/acd). They are deployment examples, not a claim
that a particular orchestrator has been tested. The Dockerfile accepts a
`GOPROXY` build argument; Compose reads it from `ACD_GOPROXY`. On a network
where `proxy.golang.org` is unreachable, build with
`ACD_GOPROXY=https://goproxy.cn,direct docker compose ... build` (or the
equivalent `--build-arg`).

## Operations

- **Idempotency**: every write and space creation carries a `request_id`.
  Replaying the same request returns the original result; reusing a request id
  with different input returns `request_conflict`.
- **Versioning**: updates use `file_id` + `base_version` and append an
  immutable version. A stale base returns `version_conflict`. Historical
  versions remain readable by id while the file is live; once the file is
  soft-deleted or expired, every historical version is rejected as well.
- **Conflicts**: folder and file names are protected by deferred unique
  constraints inside the writing transaction, not by read-then-write checks.
  Same-name conflicts return `path_conflict`.
- **Search**: only the current head of live files is indexed. Superseded text
  and soft-deleted or expired files do not appear in default search. A search
  must provide at least one of `q`, `prefix` or `metadata`; otherwise it returns
  `400 invalid_input`.
- **Pagination**: list and search `limit` defaults to 50 when omitted or 0 and
  may not exceed 200.
- **Lifecycle**: `expires_at` must be later than the current time and hides a
  file from lists, search, history and shares once passed; the bytes are
  reclaimed only by GC after no version references them. On update, sending
  `expires_at: null` clears the expiry.
- **Shares**: a share pins an exact version, returns its bearer token once,
  stores only its SHA-256 digest, and stops resolving after expiry or
  revocation.
- **GC**: dry-run by default with a 7-day grace period. Only blobs with no
  version reference are eligible. Run `acd gc` and inspect the report before
  `acd gc --apply`.

## Prototype migration

`acd migrate-library` is reserved for converting the disposable prototype
Library database into generic spaces. It must be run once, with the service
stopped, and it records completion transactionally. See
[spec.md](spec.md) for the mapping and safety rules.

The migration is a deliberate four-step operation; keep writers stopped for the
whole operation (the dry-run itself is read-only):

```bash
# 0. Back up the database and ACD_BLOB_DIR together, then drain writers.
# 1. Dry-run. This only reads the source and inventories the work.
acd migrate-library --source-schema acd_library \
  --actors-file actors.json --report migration-dryrun.json

# 2. Review migration-dryrun.json: inventory counts, per-space errors and the
#    planned target ids. Confirm that no target space or entry was created.

# 3. Apply. A resumed run reuses completed mappings; nothing is applied twice.
acd migrate-library --apply --source-schema acd_library \
  --actors-file actors.json --report migration-apply.json

# 4. Verify every mapped version and grant against the source.
acd migrate-library --verify --source-schema acd_library \
  --actors-file actors.json --report migration-verify.json
```

Every target space must report `verified`; otherwise stop and investigate
before switching traffic. `--resume` is equivalent to a repeated `--apply`.
During an apply, GC returns `temporary_failure` while the migration advisory
lock is held rather than deleting a blob the migration is about to reference.
The old schema and blob directory are left untouched, so the only safe rollback
is to keep serving the old drive; do not delete either copy until the new
service has been verified and backed up.

## Testing

Unit and integration tests need a disposable PostgreSQL database:

```bash
export ACD_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/acd_test?sslmode=disable'
go test ./core -count=1

# Full vet, race tests, REST/MCP smoke and restart persistence:
bash scripts/check-acd.sh
```

The integration tests create their own spaces and do not touch the old drive
schema. The acceptance matrix for the V2 delivery lives with the handoff
package; each A01–A24 item records the command, assertion and evidence file.
