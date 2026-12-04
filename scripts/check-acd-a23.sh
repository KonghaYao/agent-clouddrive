#!/usr/bin/env bash
# A23: build and run the example Compose stack, restart it with persistent
# volumes, read a pinned version, and take PostgreSQL away and back.
set -euo pipefail
cd "$(dirname "$0")/.."

evidence=""
if [[ "${1:-}" == "--evidence" && -n "${2:-}" ]]; then evidence=$2; mkdir -p "$evidence"; fi
dir=$(mktemp -d)
project="acd-a23-$(openssl rand -hex 4)"
compose=(docker compose -p "$project" -f deploy/acd/compose.yaml)
base=http://127.0.0.1:8090
admin=$(python3 -c 'import json; print(json.load(open("deploy/acd/actors.example.json"))["actors"][0]["tokens"][0])')
run="a23-$(openssl rand -hex 5)"
log(){ if [[ -n "$evidence" ]]; then echo "$*" | tee -a "$evidence/A23.txt"; else echo "$*"; fi; }
copy(){ [[ -n "$evidence" && -f "$1" ]] && cp "$1" "$evidence/$2" || true; }
cleanup(){
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$dir"
}
trap cleanup EXIT

wait_ready(){
  local want=${1:-200}
  for _ in $(seq 1 120); do
    code=$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "$base/readyz" 2>/dev/null || true)
    [[ "$code" == "$want" ]] && return 0
    sleep 1
  done
  echo "readyz did not become $want" >&2
  "${compose[@]}" ps >&2 || true
  "${compose[@]}" logs --no-color acd >&2 || true
  exit 1
}
json_get(){ python3 -c 'import json,sys; d=json.load(sys.stdin); print(d[sys.argv[1]])' "$1"; }

log "compose project: $project"
"${compose[@]}" config >"$dir/compose-config.txt"
copy "$dir/compose-config.txt" A23-compose-config.txt
if ! "${compose[@]}" up -d --build >"$dir/up.log" 2>&1; then
  copy "$dir/up.log" A23-compose-up.log
  echo "compose up failed" >&2
  tail -60 "$dir/up.log" >&2
  exit 1
fi
copy "$dir/up.log" A23-compose-up.log
wait_ready 200
log "compose stack is ready: $(docker compose -p "$project" ps --format '{{.Service}}={{.State}}' | tr '\n' ' ')"

status=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $admin" "$base/v2/spaces")
log "authenticated GET /v2/spaces -> $status"
[[ "$status" == "200" ]] || exit 1

space_json=$(curl -sS -H "Authorization: Bearer $admin" -H 'Content-Type: application/json' \
  -d "{\"request_id\":\"$run-space\",\"name\":\"a23 compose\",\"mode\":\"free\"}" "$base/v2/spaces")
space=$(printf '%s' "$space_json" | json_get id)
log "created space $space"

v1_json=$(curl -sS -H "Authorization: Bearer $admin" -H 'Content-Type: application/json' \
  -d "{\"request_id\":\"$run-v1\",\"path\":\"/deliverable.md\",\"data_base64\":\"$(printf 'compose version one\n' | base64 | tr -d '\n')\"}" \
  "$base/v2/spaces/$space/writes")
file=$(printf '%s' "$v1_json" | json_get file_id)
v1=$(printf '%s' "$v1_json" | json_get version_id)
log "wrote V1 file=$file version=$v1"

v2_json=$(curl -sS -H "Authorization: Bearer $admin" -H 'Content-Type: application/json' \
  -d "{\"request_id\":\"$run-v2\",\"file_id\":\"$file\",\"base_version\":\"$v1\",\"data_base64\":\"$(printf 'compose version two\n' | base64 | tr -d '\n')\"}" \
  "$base/v2/spaces/$space/writes")
v2=$(printf '%s' "$v2_json" | json_get version_id)
log "wrote V2 version=$v2"

curl -sS -H "Authorization: Bearer $admin" "$base/v2/spaces/$space/versions/$v1/content" -o "$dir/v1-before.bin"
before=$(sha256sum "$dir/v1-before.bin" | cut -d' ' -f1)
[[ "$(cat "$dir/v1-before.bin")" == "compose version one" ]] || { echo "V1 bytes differ before restart" >&2; exit 1; }
log "V1 before restart sha256=$before"

"${compose[@]}" restart acd >"$dir/restart.log" 2>&1
wait_ready 200
log "acd restarted with the same volumes"
curl -sS -H "Authorization: Bearer $admin" "$base/v2/spaces/$space/versions/$v1/content" -o "$dir/v1-after.bin"
after=$(sha256sum "$dir/v1-after.bin" | cut -d' ' -f1)
[[ "$after" == "$before" ]] || { echo "V1 bytes changed after restart" >&2; exit 1; }
head_id=$(curl -sS -H "Authorization: Bearer $admin" "$base/v2/spaces/$space/files/$file" | python3 -c 'import json,sys; print(json.load(sys.stdin)["head"]["id"])')
[[ "$head_id" == "$v2" ]] || { echo "head is not V2 after restart" >&2; exit 1; }
log "V1 after restart sha256=$after; head is V2"

"${compose[@]}" stop postgres >"$dir/db-stop.log" 2>&1
for _ in $(seq 1 20); do
  code=$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "$base/readyz" 2>/dev/null || true)
  [[ "$code" == "503" ]] && break
  sleep 0.5
done
health=$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "$base/healthz" 2>/dev/null || true)
log "postgres stopped: /readyz -> ${code:-no-response}; /healthz -> $health"
[[ "$code" == "503" ]] || { echo "readiness did not turn 503 with the database down" >&2; exit 1; }
[[ "$health" == "200" ]] || { echo "liveness did not stay 200 with the database down" >&2; exit 1; }

"${compose[@]}" start postgres >"$dir/db-start.log" 2>&1
wait_ready 200
curl -sS -H "Authorization: Bearer $admin" "$base/v2/spaces/$space/versions/$v1/content" -o "$dir/v1-recovered.bin"
recovered=$(sha256sum "$dir/v1-recovered.bin" | cut -d' ' -f1)
[[ "$recovered" == "$before" ]] || { echo "V1 bytes changed after database recovery" >&2; exit 1; }
log "postgres restarted: /readyz -> 200; V1 sha256=$recovered"

"${compose[@]}" ps >"$dir/ps.txt" 2>&1
"${compose[@]}" logs --no-color >"$dir/logs.txt" 2>&1
copy "$dir/ps.txt" A23-compose-ps.txt
copy "$dir/logs.txt" A23-compose-logs.txt
log "A23 PASS"
