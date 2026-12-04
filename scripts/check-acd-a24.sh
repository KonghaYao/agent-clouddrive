#!/usr/bin/env bash
# A24: the final product simulation over the public REST and MCP surfaces.
# Two free workspaces, two fixed long-term spaces, a coordinator, two workers,
# a read-only member and a second project. The service is restarted between the
# setup and verify phases, with a real dry-run and apply GC pass in between.
set -euo pipefail
cd "$(dirname "$0")/.."

evidence=""
if [[ "${1:-}" == "--evidence" && -n "${2:-}" ]]; then evidence=$2; mkdir -p "$evidence"; fi
: "${ACD_BIN:?ACD_BIN must point at the built acd binary}"
: "${ACD_TEST_DATABASE_URL:?provide a disposable PostgreSQL database}"
port=${ACD_A24_PORT:-28095}
url="http://127.0.0.1:$port"
dir=$(mktemp -d)
db="acd_a24_$(openssl rand -hex 6)"
pid=""
cleanup(){
  if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  psql "$ACD_TEST_DATABASE_URL" -q -c "DROP DATABASE IF EXISTS \"$db\" WITH (FORCE)" >/dev/null 2>&1 || true
  rm -rf "$dir"
}
trap cleanup EXIT
copy(){ [[ -n "$evidence" && -f "$1" ]] && cp "$1" "$evidence/$2" || true; }

psql "$ACD_TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c "CREATE DATABASE \"$db\""
dsn=$(python3 - "$ACD_TEST_DATABASE_URL" "$db" <<'PY'
import sys, urllib.parse
u = urllib.parse.urlsplit(sys.argv[1])
print(urllib.parse.urlunsplit((u.scheme, u.netloc, "/" + sys.argv[2], u.query, u.fragment)))
PY
)
export ACD_DATABASE_URL=$dsn
export ACD_BLOB_DIR="$dir/blobs"
export ACD_ACTORS_FILE="$dir/actors.json"
export ACD_URL=$url
export ACD_COORDINATOR_TOKEN=$(openssl rand -hex 24)
export ACD_WORKER_A_TOKEN=$(openssl rand -hex 24)
export ACD_WORKER_B_TOKEN=$(openssl rand -hex 24)
export ACD_READER_TOKEN=$(openssl rand -hex 24)
export ACD_COORDINATOR_ID=coordinator
export ACD_WORKER_A_ID=worker-a
export ACD_WORKER_B_ID=worker-b
export ACD_READER_ID=reader
cat >"$ACD_ACTORS_FILE" <<JSON
{"actors":[
  {"id":"coordinator","tokens":["$ACD_COORDINATOR_TOKEN"],"create_space":true},
  {"id":"worker-a","tokens":["$ACD_WORKER_A_TOKEN"],"create_space":false},
  {"id":"worker-b","tokens":["$ACD_WORKER_B_TOKEN"],"create_space":false},
  {"id":"reader","tokens":["$ACD_READER_TOKEN"],"create_space":false}
]}
JSON

log(){ if [[ -n "$evidence" ]]; then echo "$*" | tee -a "$evidence/A24.txt"; else echo "$*"; fi; }
start(){
  ACD_ADDR=127.0.0.1:$port "$ACD_BIN" serve >>"$dir/server.log" 2>&1 &
  pid=$!
  for _ in $(seq 1 100); do
    if ! kill -0 "$pid" 2>/dev/null; then cat "$dir/server.log" >&2; exit 1; fi
    if curl -fsS "$url/readyz" >/dev/null 2>&1; then return 0; fi
    sleep 0.1
  done
  cat "$dir/server.log" >&2
  echo "service did not become ready" >&2
  exit 1
}
stop(){
  if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; pid=""; fi
}

"$ACD_BIN" migrate >"$dir/migrate.txt"
log "fresh database: $db; $(tr '\n' ' ' <"$dir/migrate.txt")"
start
python3 scripts/acd_product_sim.py setup --state "$dir/state.json" --report "$dir/A24-setup.json"
copy "$dir/A24-setup.json" A24-setup.json

"$ACD_BIN" gc >"$dir/gc-dry.json"
python3 - "$dir/gc-dry.json" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
assert r["dry_run"] is True, r
print("GC dry-run: candidates=%d deleted=%d" % (len(r.get("candidates") or []), r.get("deleted", 0)))
PY
log "GC dry-run: $(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print("candidates=%d deleted=%d" % (len(r.get("candidates") or []), r.get("deleted",0)))' "$dir/gc-dry.json")"
copy "$dir/gc-dry.json" A24-gc-dryrun.json

"$ACD_BIN" gc --apply --grace 0s >"$dir/gc-apply.json"
python3 - "$dir/gc-apply.json" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
assert r["dry_run"] is False, r
print("GC apply: deleted=%d reclaimed=%d skipped=%d errors=%d" %
      (r.get("deleted", 0), r.get("reclaimed_bytes", 0), r.get("skipped", 0), len(r.get("errors") or [])))
PY
log "GC apply: $(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print("deleted=%d reclaimed=%d skipped=%d errors=%d" % (r.get("deleted",0),r.get("reclaimed_bytes",0),r.get("skipped",0),len(r.get("errors") or [])))' "$dir/gc-apply.json")"
copy "$dir/gc-apply.json" A24-gc-apply.json

"$ACD_BIN" inspect >"$dir/inspect-before.json"
log "inspect before restart: $(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print("spaces=%d live_files=%d versions=%d blobs=%d orphan_blobs=%d" % (r["spaces"],r["live_files"],r["versions"],r["blobs"],r["orphan_blobs"]))' "$dir/inspect-before.json")"
copy "$dir/inspect-before.json" A24-inspect-before-restart.json

stop
log "service stopped; restarting with the same database and blob directory"
start
python3 scripts/acd_product_sim.py verify --state "$dir/state.json" --report "$dir/A24-verify.json" --inspect "$dir/inspect-before.json"
copy "$dir/A24-verify.json" A24-verify.json

"$ACD_BIN" verify --full >"$dir/verify-full.json"
python3 - "$dir/verify-full.json" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
assert r["failed"] == 0, r
print("full verify: checked=%d failed=0" % r["checked"])
PY
log "full verify: $(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print("checked=%d failed=%d" % (r["checked"],r["failed"]))' "$dir/verify-full.json")"
copy "$dir/verify-full.json" A24-verify-full.json

"$ACD_BIN" inspect >"$dir/inspect-after.json"
log "inspect after restart: $(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print("spaces=%d live_files=%d versions=%d blobs=%d orphan_blobs=%d" % (r["spaces"],r["live_files"],r["versions"],r["blobs"],r["orphan_blobs"]))' "$dir/inspect-after.json")"
copy "$dir/inspect-after.json" A24-inspect-after-restart.json

stop
log "A24 PASS"
