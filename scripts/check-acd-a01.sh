#!/usr/bin/env bash
# A01: a clean database, one process, generic dependency graph, schema, OpenAPI,
# MCP tool list, and unreachable legacy entrypoints.
set -euo pipefail
cd "$(dirname "$0")/.."

evidence=""
if [[ "${1:-}" == "--evidence" && -n "${2:-}" ]]; then evidence=$2; mkdir -p "$evidence"; fi
: "${ACD_BIN:?ACD_BIN must point at the built acd binary}"
: "${ACD_TEST_DATABASE_URL:?provide a disposable PostgreSQL database}"
port=${ACD_A01_PORT:-28094}
url="http://127.0.0.1:$port"
dir=$(mktemp -d)
db="acd_a01_$(openssl rand -hex 6)"
pid=""
cleanup(){
  if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  psql "$ACD_TEST_DATABASE_URL" -q -c "DROP DATABASE IF EXISTS \"$db\" WITH (FORCE)" >/dev/null 2>&1 || true
  rm -rf "$dir"
}
trap cleanup EXIT

psql "$ACD_TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c "CREATE DATABASE \"$db\""
dsn=$(python3 - "$ACD_TEST_DATABASE_URL" "$db" <<'PY'
import sys, urllib.parse
u = urllib.parse.urlsplit(sys.argv[1])
print(urllib.parse.urlunsplit((u.scheme, u.netloc, "/" + sys.argv[2], u.query, u.fragment)))
PY
)
token=$(openssl rand -hex 24)
log(){ if [[ -n "$evidence" ]]; then echo "$*" | tee -a "$evidence/A01.txt"; else echo "$*"; fi; }
finish(){
  if [[ -n "$evidence" ]]; then
    copy(){ [[ -f "$1" ]] && cp "$1" "$2" || true; }
    copy "$dir/migrate.txt" "$evidence/A01-migrate.txt"
    copy "$dir/healthz.json" "$evidence/A01-healthz.json"
    copy "$dir/deps-summary.txt" "$evidence/A01-deps.txt"
    copy "$dir/schema.txt" "$evidence/A01-schema.txt"
    copy "$dir/openapi.txt" "$evidence/A01-openapi.txt"
    copy "$dir/mcp-tools.json" "$evidence/A01-mcp-tools.json"
  fi
}
trap 'finish; cleanup' EXIT

ACD_DATABASE_URL=$dsn ACD_BLOB_DIR="$dir/blobs" "$ACD_BIN" migrate >"$dir/migrate.txt"
log "fresh database: $db; migrate: $(tr '\n' ' ' <"$dir/migrate.txt")"

cat >"$dir/actors.json" <<JSON
{"actors":[{"id":"a01-admin","tokens":["$token"],"create_space":true}]}
JSON

ACD_ADDR=127.0.0.1:$port ACD_DATABASE_URL=$dsn ACD_BLOB_DIR="$dir/blobs" \
  ACD_ACTORS_FILE="$dir/actors.json" "$ACD_BIN" serve >"$dir/server.log" 2>&1 &
pid=$!
ready=false
for _ in $(seq 1 100); do
  if ! kill -0 "$pid" 2>/dev/null; then cat "$dir/server.log" >&2; exit 1; fi
  if curl -fsS "$url/readyz" >/dev/null 2>&1; then ready=true; break; fi
  sleep 0.1
done
if [[ "$ready" != true ]]; then cat "$dir/server.log" >&2; echo "server did not become ready" >&2; exit 1; fi

children=$(pgrep -P "$pid" 2>/dev/null | wc -l | tr -d ' ' || true)
log "one process pid=$pid; children=$children"
[[ "$children" == "0" ]] || { echo "server spawned child processes"; exit 1; }

curl -fsS "$url/healthz" >"$dir/healthz.json"
for endpoint in "$url/healthz" "$url/readyz" "$url/v2/spaces"; do
  code=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $token" "$endpoint")
  log "GET $endpoint -> $code"
  [[ "$code" =~ ^(200|401)$ ]] || exit 1
done
code=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $token" "$url/v2/spaces")
[[ "$code" == "200" ]] || { echo "authenticated /v2/spaces returned $code"; exit 1; }

# The active dependency graph must not contain the legacy product or its infra.
go list -deps ./cmd/acd >"$dir/deps.txt"
python3 - "$dir/deps.txt" "$dir/deps-summary.txt" <<'PY'
import sys
deps = [line.strip() for line in open(sys.argv[1]) if line.strip()]
bad_tokens = ["internal/library", "cmd/library", "internal/artifacts", "cmd/api", "cmd/worker",
              "cmd/maintenance", "internal/transport", "minio", "nats", "aws-sdk", "s3"]
bad = [d for d in deps if any(token in d for token in bad_tokens)]
with open(sys.argv[2], "w") as out:
    print("dependencies=%d" % len(deps), file=out)
    for d in deps:
        print(d, file=out)
    if bad:
        print("FORBIDDEN DEPENDENCIES: %s" % bad, file=out)
PY
if grep -q '^FORBIDDEN DEPENDENCIES' "$dir/deps-summary.txt"; then
  cat "$dir/deps-summary.txt" >&2; exit 1
fi
log "$(head -n 1 "$dir/deps-summary.txt"); no legacy product or infrastructure dependencies"

# Schema: only the generic tables and columns, no product vocabulary.
psql "$dsn" -Atc "SELECT table_name FROM information_schema.tables WHERE table_schema='acd' ORDER BY 1" >"$dir/tables.txt"
psql "$dsn" -Atc "SELECT table_name||'.'||column_name FROM information_schema.columns WHERE table_schema='acd' ORDER BY 1" >"$dir/columns.txt"
python3 - "$dir/tables.txt" "$dir/columns.txt" "$dir/schema.txt" <<'PY'
import sys
tables = [t for t in open(sys.argv[1]).read().split() if t]
expected = {"spaces", "entries", "files", "versions", "space_folders", "blobs", "search_docs",
            "shares", "grants", "requests", "migration_state", "legacy_requests", "schema_migrations"}
out = open(sys.argv[3], "w")
print("tables=%s" % tables, file=out)
if set(tables) != expected:
    print("unexpected tables: missing=%s extra=%s" % (expected - set(tables), set(tables) - expected), file=out)
    raise SystemExit(1)
forbidden = ("project", "board", "session", "task", "agent", "artifact", "library")
bad = [c for c in open(sys.argv[2]).read().split()
       if any(word in c.split(".")[0] or word in c.split(".")[1] for word in forbidden)]
if bad:
    print("product vocabulary in schema: %s" % bad, file=out)
    raise SystemExit(1)
print("A01 schema: %d generic tables, no product vocabulary" % len(tables), file=out)
PY
log "$(tail -n 1 "$dir/schema.txt")"

# OpenAPI paths and MCP tools: no product concepts, exactly the documented set.
ruby -ryaml -e 'd=YAML.load_file(ARGV[0]); puts d["paths"].keys' docs/acd-v2/openapi.yaml >"$dir/paths.txt"
python3 - "$dir/paths.txt" "$dir/openapi.txt" <<'PY'
import sys
paths = [p.strip() for p in open(sys.argv[1]) if p.strip()]
out = open(sys.argv[2], "w")
expected = {"/healthz", "/readyz", "/v2/spaces", "/v2/spaces/{space}", "/v2/spaces/{space}/entries",
            "/v2/spaces/{space}/resolve", "/v2/spaces/{space}/folders", "/v2/spaces/{space}/folders/{id}",
            "/v2/spaces/{space}/writes", "/v2/spaces/{space}/files/{id}", "/v2/spaces/{space}/files/{id}/versions",
            "/v2/spaces/{space}/versions/{id}", "/v2/spaces/{space}/versions/{id}/content",
            "/v2/spaces/{space}/search", "/v2/spaces/{space}/shares", "/v2/spaces/{space}/shares/{id}",
            "/v2/spaces/{space}/grants", "/v2/spaces/{space}/grants/{actor}", "/s/{token}"}
print("paths=%d" % len(paths), file=out)
for p in paths:
    print(p, file=out)
if set(paths) != expected or len(paths) != 19:
    print("unexpected paths: %s" % (set(paths) ^ expected), file=out)
    raise SystemExit(1)
if any(word in p.lower() for p in paths for word in ("project", "board", "session", "task", "agent")):
    print("product vocabulary in paths", file=out)
    raise SystemExit(1)
print("A01 openapi: %d generic paths" % len(paths), file=out)
PY
log "$(tail -n 1 "$dir/openapi.txt")"

curl -fsS -H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' "$url/mcp" >"$dir/mcp-tools.json"
python3 - "$dir/mcp-tools.json" <<'PY'
import json, sys
data = json.load(open(sys.argv[1]))
names = sorted(t["name"] for t in data["result"]["tools"])
expected = sorted(["space_list", "space_get", "entry_list", "entry_resolve", "folder_create", "folder_move",
                   "folder_delete", "file_write", "file_get", "file_update", "file_delete", "version_list",
                   "version_read", "file_search", "grant_list", "grant_set", "grant_revoke"])
if names != expected or len(names) != 17:
    print("MCP tools mismatch (%d): %s" % (len(names), names))
    raise SystemExit(1)
print("MCP tools: %d generic tools" % len(names))
PY
log "$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("MCP tools: %d generic tools" % len(d["result"]["tools"]))' "$dir/mcp-tools.json")"

# Legacy network-drive entrypoints are not mounted on this process.
for endpoint in /v1/session /drive/auth/login /v1/delegation/start /v1/spaces /v2/artifacts; do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$url$endpoint")
  log "legacy $endpoint -> $code"
  [[ "$code" == "404" ]] || { echo "legacy endpoint is reachable: $endpoint"; exit 1; }
done

# Removed v2-era product packages stay removed.
for path in cmd/library internal/libraryhttp internal/librarymcp docs/library-api.md docs/library-mcp.md; do
  [[ ! -e "$path" ]] || { echo "removed path still exists: $path"; exit 1; }
done
log "A01 PASS"
