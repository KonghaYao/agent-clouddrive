#!/usr/bin/env bash
# Run only against a disposable PostgreSQL database.
set -euo pipefail
cd "$(dirname "$0")/.."
export DATABASE_URL=${ACD_TEST_DATABASE_URL:?provide a disposable PostgreSQL database}
d=$(mktemp -d)
pid=
cleanup(){ if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" || true; fi; rm -rf "$d"; }
trap cleanup EXIT
pkgs=(./core/... ./internal/libraryhttp ./internal/librarymcp ./cmd/library)
go vet "${pkgs[@]}"
go test -race -count=1 "${pkgs[@]}"
go build -o "$d/server" ./cmd/library
export ACD_ADDR=127.0.0.1:${ACD_TEST_PORT:-18090} ACD_DATA="$d/data" ACD_ACTORS_FILE="$d/actors"
export ACD_URL=http://$ACD_ADDR ACD_TOKEN=$(openssl rand -hex 24) ACD_OTHER_TOKEN=$(openssl rand -hex 24)
space=$(openssl rand -hex 16)
cat >"$ACD_ACTORS_FILE" <<JSON
[{"space":"a-$space","id":"writer","write":true,"token":"$ACD_TOKEN"},
 {"space":"b-$space","id":"other","write":true,"token":"$ACD_OTHER_TOKEN"}]
JSON
start(){
"$d/server" &
pid=$!
for i in {1..80}; do
 kill -0 "$pid"
 if curl -fsS "$ACD_URL/readyz" >/dev/null 2>&1; then break; fi
 sleep .1
done
curl -fsS "$ACD_URL/readyz" >/dev/null
}
start
python3 scripts/library_smoke.py
api(){ curl -fsS -H "Authorization: Bearer $ACD_TOKEN" "$ACD_URL/v2/library$1"; }
api "" > "$d/tree"
id=$(python3 -c 'import json,sys;print(json.load(sys.stdin)["files"][0]["id"])' < "$d/tree")
api "/versions/$id" > "$d/original"
kill "$pid"
wait "$pid"
pid=
start
api "" | cmp "$d/tree" -
api "/versions/$id" | cmp "$d/original" -
echo "PASS  tree and pinned bytes survive service restart"
