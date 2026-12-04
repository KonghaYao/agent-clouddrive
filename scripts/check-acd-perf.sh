#!/usr/bin/env bash
# Single-node baseline: 10k files, 10% history updates, mixed Chinese/English,
# two concurrency levels, search, reindex, startup time and resident memory.
set -euo pipefail
cd "$(dirname "$0")/.."

evidence=""
if [[ "${1:-}" == "--evidence" && -n "${2:-}" ]]; then evidence=$2; mkdir -p "$evidence"; fi
: "${ACD_BIN:?ACD_BIN must point at the built acd binary}"
: "${ACD_TEST_DATABASE_URL:?provide a disposable PostgreSQL database}"
port=${ACD_PERF_PORT:-28096}
url="http://127.0.0.1:$port"
dir=$(mktemp -d)
db="acd_perf_$(openssl rand -hex 6)"
token=$(openssl rand -hex 24)
pid=""
cleanup(){
  if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  psql "$ACD_TEST_DATABASE_URL" -q -c "DROP DATABASE IF EXISTS \"$db\" WITH (FORCE)" >/dev/null 2>&1 || true
  rm -rf "$dir"
}
trap cleanup EXIT
copy(){ [[ -n "$evidence" && -f "$1" ]] && cp "$1" "$evidence/$2" || true; }
log(){ if [[ -n "$evidence" ]]; then echo "$*" | tee -a "$evidence/PERF.txt"; else echo "$*"; fi; }
now(){ python3 -c 'import time; print("%.3f" % time.time())'; }

psql "$ACD_TEST_DATABASE_URL" -v ON_ERROR_STOP=1 -q -c "CREATE DATABASE \"$db\""
dsn=$(python3 - "$ACD_TEST_DATABASE_URL" "$db" <<'PY'
import sys, urllib.parse
u = urllib.parse.urlsplit(sys.argv[1])
print(urllib.parse.urlunsplit((u.scheme, u.netloc, "/" + sys.argv[2], u.query, u.fragment)))
PY
)
cat >"$dir/actors.json" <<JSON
{"actors":[{"id":"perf-admin","tokens":["$token"],"create_space":true}]}
JSON
export ACD_DATABASE_URL=$dsn
export ACD_BLOB_DIR="$dir/blobs"
ACD_DATABASE_URL=$dsn ACD_BLOB_DIR="$dir/blobs" "$ACD_BIN" migrate >"$dir/migrate.txt"

started=$(now)
ACD_ADDR=127.0.0.1:$port ACD_DATABASE_URL=$dsn ACD_BLOB_DIR="$dir/blobs" \
  ACD_ACTORS_FILE="$dir/actors.json" ACD_LOG_LEVEL=warn "$ACD_BIN" serve >"$dir/server.log" 2>&1 &
pid=$!
for _ in $(seq 1 120); do
  if curl -fsS "$url/readyz" >/dev/null 2>&1; then break; fi
  sleep 0.1
done
curl -fsS "$url/readyz" >/dev/null || { cat "$dir/server.log" >&2; exit 1; }
startup_ms=$(python3 -c "print(round(($(now)-$started)*1000,1))")
log "startup: ${startup_ms}ms; admin token and space are scoped to this run"

python3 scripts/acd_perf.py --url "$url" --token "$token" \
  --files 10000 --updates 1000 --writes-concurrency 4 --updates-concurrency 16 \
  --searches 20 --search-concurrency 4 --seed 42 --report "$dir/perf.json" >"$dir/perf.out"
copy "$dir/perf.json" perf.json

rss_kb=$(ps -o rss= -p "$pid" | tr -d ' ')
index_bytes=$(psql "$dsn" -Atc "SELECT pg_total_relation_size('acd.search_docs')")
index_pretty=$(psql "$dsn" -Atc "SELECT pg_size_pretty(pg_total_relation_size('acd.search_docs'))")

reindex_started=$(now)
ACD_DATABASE_URL=$dsn ACD_BLOB_DIR="$dir/blobs" "$ACD_BIN" reindex >"$dir/reindex.json"
reindex_seconds=$(python3 -c "print(round($(now)-$reindex_started,3))")
copy "$dir/reindex.json" perf-reindex.json
index_after=$(psql "$dsn" -Atc "SELECT pg_total_relation_size('acd.search_docs')")

ACD_DATABASE_URL=$dsn ACD_BLOB_DIR="$dir/blobs" "$ACD_BIN" inspect >"$dir/inspect.json"
copy "$dir/inspect.json" perf-inspect.json

python3 - "$dir/perf.json" "$dir/perf-summary.json" "$startup_ms" "$rss_kb" "$index_bytes" "$index_after" "$reindex_seconds" <<'PY'
import json, sys
perf = json.load(open(sys.argv[1]))
summary = {
    "startup_ms": float(sys.argv[3]),
    "rss_kb_after_load": int(sys.argv[4]),
    "search_docs_bytes": int(sys.argv[5]),
    "search_docs_bytes_after_reindex": int(sys.argv[6]),
    "reindex_seconds": float(sys.argv[7]),
    "data": perf["data"],
    "write": perf["write"],
    "update": perf["update"],
    "search": perf["search"],
    "environment": perf["environment"],
}
with open(sys.argv[2], "w") as out:
    json.dump(summary, out, ensure_ascii=False, indent=2, sort_keys=True)
    out.write("\n")
print("startup_ms=%s rss_kb=%s search_docs=%sB reindex=%ss" %
      (sys.argv[3], sys.argv[4], sys.argv[5], sys.argv[7]))
print("write p50=%sms p95=%sms errors=%d; update p50=%sms p95=%sms errors=%d" %
      (perf["write"]["p50_ms"], perf["write"]["p95_ms"], perf["write"]["errors"],
       perf["update"]["p50_ms"], perf["update"]["p95_ms"], perf["update"]["errors"]))
for query, row in sorted(perf["search"]["by_query"].items()):
    print("search %s: p50=%sms p95=%sms mean_hits=%s" %
          (query, row["p50_ms"], row["p95_ms"], row["mean_hits"]))
PY
copy "$dir/perf-summary.json" perf-summary.json
log "PERF PASS (10k files, 1k updates, two write concurrency levels, reindex recorded)"
