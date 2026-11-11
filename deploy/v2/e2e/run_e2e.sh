#!/usr/bin/env bash
# Repeatable local v2 e2e:
#   setup -> compose data plane -> migrations -> Logto provisioning ->
#   host API/worker/Web -> dedicated user -> public negative checks ->
#   real Chrome login/upload/search/download/share/logout.
#
# No secret is printed. Requires Docker Desktop, openssl, Go, Node, and the
# system Google Chrome; playwright-core comes from web/node_modules.
set -euo pipefail

E2E_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
V2_DIR="$(cd "$E2E_DIR/.." && pwd)"
ROOT="$(cd "$V2_DIR/../.." && pwd)"
RUNTIME="${DRIVE_E2E_RUNTIME:-/tmp/clouddrive-v2-e2e}"
PUBLIC="${DRIVE_E2E_BASE_URL:-https://drive.localhost}"
WEB_UPSTREAM="${DRIVE_E2E_WEB_UPSTREAM:-http://host.docker.internal:5173}"
API_UPSTREAM="${DRIVE_E2E_API_UPSTREAM:-http://host.docker.internal:8080}"
GOTOOLCHAIN="${GOTOOLCHAIN:-go1.25.0}"
export GOTOOLCHAIN

mkdir -p "$RUNTIME/logs"
chmod 700 "$RUNTIME" "$RUNTIME/logs"

cleanup() {
  for pid in "${API_PID:-}" "${WORKER_PID:-}" "${WEB_PID:-}"; do
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  done
  docker rm -f clouddrive-v2-e2e-anydoc clouddrive-v2-e2e-preview >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "== setup =="
python3 "$V2_DIR/setup.py" --self-signed --public-url "$PUBLIC" \
  --web-upstream "$WEB_UPSTREAM" --api-upstream "$API_UPSTREAM" \
  --gateway-bind-address 127.0.0.1 --logto-admin-endpoint http://localhost:3002

echo "== compose =="
cd "$V2_DIR"
docker compose -f compose.yaml -f e2e/compose.override.yaml up -d
docker compose -f compose.yaml -f e2e/compose.override.yaml up -d --force-recreate gateway
for _ in $(seq 1 60); do
  healthy=$(docker compose -f compose.yaml -f e2e/compose.override.yaml ps --format '{{.Service}} {{.Health}}')
  if printf '%s\n' "$healthy" | grep -qx 'postgres healthy' && printf '%s\n' "$healthy" | grep -qx 'logto healthy'; then
    break
  fi
  sleep 2
done

echo "== migrate =="
cd "$ROOT"
source "$E2E_DIR/env.sh"
"$E2E_DIR/bootstrap_provisioner.sh"
PROVISIONER_CREDENTIALS="$RUNTIME/provisioner-credentials.json"
python3 - "$V2_DIR/secrets/logto-app-secrets.json" "$PROVISIONER_CREDENTIALS" <<'PY'
import json, sys
from pathlib import Path
source, target = map(Path, sys.argv[1:3])
app = json.loads(source.read_text())["apps"]["provisioner"]
target.write_text(json.dumps({"client_id": app["client_id"], "client_secret": app["client_secret"]}))
target.chmod(0o600)
PY
LOGTO_MANAGEMENT_CREDENTIALS_FILE="$PROVISIONER_CREDENTIALS" \
  python3 deploy/v2/provision.py --public-url "$PUBLIC" --management-url "${DRIVE_LOGTO_MANAGEMENT_URL:-http://127.0.0.1:3001}"
rm -f "$PROVISIONER_CREDENTIALS"
go run ./cmd/maintenance migrate

echo "== build =="
VITE_AUTH_MODE=logto npm --prefix web run build
mkdir -p "$RUNTIME/bin"
go build -o "$RUNTIME/bin/api" ./cmd/api
go build -o "$RUNTIME/bin/worker" ./cmd/worker

echo "== converters =="
# The host API/worker reach these adapters through the loopback URLs exported
# by env.sh. Compose does not provide converter services in the v2 data plane.
CONVERTER_IMAGE="${DRIVE_E2E_CONVERTER_IMAGE:-clouddrive-converter:local}"
if ! docker image inspect "$CONVERTER_IMAGE" >/dev/null 2>&1; then
  docker build -f converters/Dockerfile --target base -t "$CONVERTER_IMAGE" "$ROOT"
fi
start_converter() {
  local name=$1 port=$2 mode=$3
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker run -d --name "$name" \
    -p "127.0.0.1:$port:8090" \
    -e ADAPTER_MODE="$mode" \
    -e ADAPTER_TOKEN="$DRIVE_CONVERTER_TOKEN" \
    -e PREVIEW_INTERNAL_URL=http://127.0.0.1:8090 \
    "$CONVERTER_IMAGE" >/dev/null
}
start_converter clouddrive-v2-e2e-anydoc 8090 anydoc
start_converter clouddrive-v2-e2e-preview 8091 preview
for port in 8090 8091; do
  for _ in $(seq 1 60); do
    curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null 2>&1 && break
    sleep 1
  done
  curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null || { echo "converter on $port failed to start"; exit 1; }
done

echo "== start host services =="
pkill -f "$RUNTIME/bin/api" 2>/dev/null || true
pkill -f "$RUNTIME/bin/worker" 2>/dev/null || true
pkill -f "deploy/v2/e2e/serve_web.py" 2>/dev/null || true
sleep 1
"$RUNTIME/bin/api" >"$RUNTIME/logs/api.log" 2>&1 &
API_PID=$!
"$RUNTIME/bin/worker" >"$RUNTIME/logs/worker.log" 2>&1 &
WORKER_PID=$!
python3 deploy/v2/e2e/serve_web.py >"$RUNTIME/logs/web.log" 2>&1 &
WEB_PID=$!
for _ in $(seq 1 60); do
  if curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && curl -fsS http://127.0.0.1:5173/healthz >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
curl -fsS http://127.0.0.1:8080/healthz >/dev/null || { echo "API failed to start"; tail -20 "$RUNTIME/logs/api.log"; exit 1; }

echo "== dedicated users =="
python3 deploy/v2/e2e/create_user.py \
  --credentials-file "$V2_DIR/secrets/logto-app-secrets.json" \
  --output "$RUNTIME/user.json"
DRIVE_E2E_USER_EMAIL="clouddrive-e2e-b@example.invalid" \
  python3 deploy/v2/e2e/create_user.py \
  --credentials-file "$V2_DIR/secrets/logto-app-secrets.json" \
  --output "$RUNTIME/user_b.json"

echo "== browser e2e (organization A) =="
DRIVE_E2E_USER_FILE="$RUNTIME/user.json" DRIVE_E2E_BASE_URL="$PUBLIC" \
  DRIVE_E2E_EVIDENCE_FILE="$RUNTIME/evidence_a.json" \
  node deploy/v2/e2e/browser_e2e.mjs

echo "== negative checks =="
DRIVE_E2E_USER_FILE="$RUNTIME/user.json" DRIVE_E2E_BASE_URL="$PUBLIC" python3 deploy/v2/e2e/negative_checks.py

echo "== browser e2e (organization B) =="
DRIVE_E2E_USER_FILE="$RUNTIME/user_b.json" DRIVE_E2E_BASE_URL="$PUBLIC" \
  DRIVE_E2E_EVIDENCE_FILE="$RUNTIME/evidence_b.json" \
  node deploy/v2/e2e/browser_e2e.mjs

echo "== organization isolation and third-party Agent e2e =="
DRIVE_E2E_RUNTIME="$RUNTIME" DRIVE_E2E_BASE_URL="$PUBLIC" \
  python3 deploy/v2/e2e/organization_e2e.py
