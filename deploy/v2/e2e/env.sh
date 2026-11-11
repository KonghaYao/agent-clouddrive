#!/usr/bin/env bash
# Source this file to run the v2 API/worker on the host against the Compose
# data plane. It reads secrets from deploy/v2/secrets and never prints them.
set -euo pipefail

E2E_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
V2_DIR="$(cd "$E2E_DIR/.." && pwd)"
ROOT="$(cd "$V2_DIR/../.." && pwd)"
SECRETS="$V2_DIR/secrets"
RUNTIME="${DRIVE_E2E_RUNTIME:-/tmp/clouddrive-v2-e2e}"

export DRIVE_DATABASE_URL
DRIVE_DATABASE_URL="$(sed 's#@postgres:5432/#@127.0.0.1:55432/#' "$SECRETS/clouddrive_db_url")"
export DRIVE_STORAGE_MODE=local
export DRIVE_ARTIFACT_LOCAL_ROOT="$RUNTIME/artifacts"
export DRIVE_ORIGINAL_STORE="${DRIVE_E2E_ORIGINAL_STORE:-s3}"
if [ "$DRIVE_ORIGINAL_STORE" = "s3" ]; then
  export DRIVE_S3_ORIGINAL_ENDPOINT="${DRIVE_S3_ORIGINAL_ENDPOINT:-http://127.0.0.1:9000}"
  export DRIVE_S3_ORIGINAL_REGION="${DRIVE_S3_ORIGINAL_REGION:-us-east-1}"
  export DRIVE_S3_ORIGINAL_BUCKET="${DRIVE_S3_ORIGINAL_BUCKET:-drive-v2}"
  export DRIVE_S3_ORIGINAL_PREFIX="${DRIVE_S3_ORIGINAL_PREFIX:-originals/}"
  export DRIVE_S3_ORIGINAL_TEMP_DIR="$RUNTIME/original-uploads"
  export DRIVE_S3_ORIGINAL_FORCE_PATH_STYLE=true
  export DRIVE_S3_ORIGINAL_ACCESS_KEY_FILE="$SECRETS/v2_s3_access_key"
  export DRIVE_S3_ORIGINAL_SECRET_KEY_FILE="$SECRETS/v2_s3_secret_key"
else
  export DRIVE_LOCAL_ORIGINAL_ROOT="$RUNTIME/originals"
fi
export DRIVE_MEILI_URL=http://127.0.0.1:7700
export DRIVE_MEILI_API_KEY_FILE="$SECRETS/v2_meili_master_key"
export DRIVE_MEILI_INDEX=drive-v2
export DRIVE_NATS_URL="nats://$(cat "$SECRETS/v2_nats_token")@127.0.0.1:4222"
export DRIVE_NATS_STREAM=DRIVE_V2
export DRIVE_NODE_ID=clouddrive-v2-e2e
export DRIVE_LISTEN=127.0.0.1:8080
export DRIVE_MCP_LISTEN=127.0.0.1:8081
export DRIVE_PUBLIC_URL=https://drive.localhost
export DRIVE_MCP_PUBLIC_URL=https://drive.localhost/mcp
export DRIVE_OAUTH_AUDIENCE=agent-clouddrive
export DRIVE_ALLOWED_ORIGINS=https://drive.localhost
export DRIVE_CONVERTER_TOKEN=local-preview
# Host-run e2e uses loopback converter adapters. Compose deployments set
# service origins explicitly; without these, host processes fall back to the
# in-container names anydoc:8090/preview:8090, which do not resolve here.
export DRIVE_ANYDOC_URL="${DRIVE_ANYDOC_URL:-http://127.0.0.1:8090}"
export DRIVE_PREVIEW_INTERNAL_URL="${DRIVE_PREVIEW_INTERNAL_URL:-http://127.0.0.1:8091}"
export DRIVE_OCIS_INTERNAL_URL=http://local-original
export DRIVE_CA_CERT_FILE="$SECRETS/tls_certificate"

export DRIVE_BFF_ENABLED=1
export DRIVE_AUTH_PROVIDER=logto
export DRIVE_BFF_ISSUER=https://drive.localhost/oidc
export DRIVE_BFF_PUBLIC_URL=https://drive.localhost
export DRIVE_BFF_CREDENTIALS_FILE="$SECRETS/logto-app-secrets.json"
export DRIVE_BFF_API_AUDIENCE=https://drive.localhost/v2
export DRIVE_BFF_API_UPSTREAM=http://127.0.0.1:8080
export DRIVE_BFF_SESSION_KEY_FILE="$SECRETS/bff_session_key"
export DRIVE_LOGTO_MANAGEMENT_URL=http://127.0.0.1:3001
export DRIVE_LOGTO_MANAGEMENT_RESOURCE=https://default.logto.app/api
export DRIVE_LOGTO_MANAGEMENT_CREDENTIALS_FILE="$SECRETS/logto-app-secrets.json"

mkdir -p "$RUNTIME/artifacts" "$RUNTIME/originals" "$RUNTIME/original-uploads"
chmod 700 "$RUNTIME" "$RUNTIME/artifacts" "$RUNTIME/originals" "$RUNTIME/original-uploads"

cd "$ROOT"
