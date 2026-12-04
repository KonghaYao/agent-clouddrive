#!/usr/bin/env bash
# Exercise the generic ACD V2 service against a disposable PostgreSQL database.
# Requires: Go, PostgreSQL reachable through ACD_TEST_DATABASE_URL, Python 3,
# curl and openssl. The service and its blob directory are temporary.
set -euo pipefail
cd "$(dirname "$0")/.."

export ACD_TEST_DATABASE_URL=${ACD_TEST_DATABASE_URL:?provide a disposable PostgreSQL database}
d=$(mktemp -d)
pid=
cleanup(){
  if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  rm -rf "$d"
}
trap cleanup EXIT

pkgs=(./core/... ./internal/acdauth ./internal/acdhttp ./internal/acdmcp ./internal/acdmigrate ./cmd/acd)
go vet "${pkgs[@]}"
go test -race -p 1 -count=1 "${pkgs[@]}"
go build -o "$d/server" ./cmd/acd

export ACD_ADDR=127.0.0.1:${ACD_TEST_PORT:-28090}
export ACD_URL=http://$ACD_ADDR
export ACD_DATABASE_URL=$ACD_TEST_DATABASE_URL
export ACD_BLOB_DIR="$d/blobs"
export ACD_ACTORS_FILE="$d/actors.json"
export ACD_ADMIN_TOKEN=$(openssl rand -hex 24)
export ACD_OUTSIDER_TOKEN=$(openssl rand -hex 24)
export ACD_ADMIN_ID=smoke-admin
export ACD_OUTSIDER_ID=smoke-outsider
# Stable for both runs so the restart replays the same requests; unique per
# check invocation so stale state from an earlier run is never replayed.
export ACD_SMOKE_RUN_ID="check-$(openssl rand -hex 8)"
cat >"$ACD_ACTORS_FILE" <<JSON
{"actors":[
  {"id":"smoke-admin","tokens":["$ACD_ADMIN_TOKEN"],"create_space":true},
  {"id":"smoke-outsider","tokens":["$ACD_OUTSIDER_TOKEN"],"create_space":false}
]}
JSON

start(){
  "$d/server" serve >>"$d/server.log" 2>&1 &
  pid=$!
  for _ in $(seq 1 100); do
    if ! kill -0 "$pid" 2>/dev/null; then
      cat "$d/server.log" >&2
      echo "server exited before becoming ready" >&2
      exit 1
    fi
    if curl -fsS "$ACD_URL/readyz" >/dev/null 2>&1; then return 0; fi
    sleep 0.1
  done
  echo "server did not become ready" >&2
  cat "$d/server.log" >&2
  exit 1
}

start
python3 scripts/acd_smoke.py
kill "$pid"
wait "$pid" 2>/dev/null || true
pid=

start
echo "restarting the service and replaying the same requests"
python3 scripts/acd_smoke.py
kill "$pid"
wait "$pid" 2>/dev/null || true
pid=

echo "CHECK-ACD PASS"
