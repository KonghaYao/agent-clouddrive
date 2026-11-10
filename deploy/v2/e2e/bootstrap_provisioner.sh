#!/usr/bin/env bash
# Local e2e only: create the first default-tenant M2M provisioner app directly
# in the Logto database when no provisioner credentials exist yet. This is the
# one bootstrap step Logto OSS cannot do through its own Management API.
set -euo pipefail

E2E_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
V2_DIR="$(cd "$E2E_DIR/.." && pwd)"
SECRETS="$V2_DIR/secrets"
RUNTIME="${DRIVE_E2E_RUNTIME:-/tmp/clouddrive-v2-e2e}"
BOOTSTRAP="$RUNTIME/bootstrap-provisioner.json"
COMPOSE=(docker compose -f "$V2_DIR/compose.yaml" -f "$V2_DIR/e2e/compose.override.yaml")

if python3 - "$SECRETS/logto-app-secrets.json" <<'PY'
import json, sys
from pathlib import Path
path = Path(sys.argv[1])
if path.is_file():
    data = json.loads(path.read_text())
    app = data.get("apps", {}).get("provisioner", {})
    raise SystemExit(0 if app.get("client_id") and app.get("client_secret") else 1)
raise SystemExit(1)
PY
then
  echo "provisioner credentials already present"
  exit 0
fi

mkdir -p "$RUNTIME"
chmod 700 "$RUNTIME"
umask 077
python3 - "$BOOTSTRAP" <<'PY'
import json, secrets, string, sys
from pathlib import Path
alphabet = string.ascii_lowercase + string.digits
app_id = ''.join(secrets.choice(alphabet) for _ in range(21))
secret = secrets.token_urlsafe(24)
path = Path(sys.argv[1])
path.write_text(json.dumps({"app_id": app_id, "client_id": app_id, "client_secret": secret}))
path.chmod(0o600)
PY

APP_ID=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["app_id"])' "$BOOTSTRAP")
SECRET=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["client_secret"])' "$BOOTSTRAP")

"${COMPOSE[@]}" exec -T postgres sh -c "PGPASSWORD=\$(cat /run/secrets/postgres_password) psql -U clouddrive -d logto -v ON_ERROR_STOP=1" <<SQL
INSERT INTO applications(tenant_id,id,name,secret,type,oidc_client_metadata,custom_client_metadata,custom_data)
VALUES('default','$APP_ID','Agent CloudDrive Provisioner','$SECRET','MachineToMachine','{"redirectUris":[],"postLogoutRedirectUris":[]}','{}','{"clouddrive_app":"provisioner","clouddrive_version":"2"}')
ON CONFLICT (id) DO NOTHING;
INSERT INTO applications_roles(tenant_id,id,application_id,role_id)
SELECT 'default','rel-' || substr('$APP_ID',1,17),'$APP_ID',id FROM roles WHERE tenant_id='default' AND name='Logto Management API access'
ON CONFLICT (id) DO NOTHING;
SQL

cd "$V2_DIR"
LOGTO_MANAGEMENT_CREDENTIALS_FILE="$BOOTSTRAP" python3 provision.py \
  --public-url "${DRIVE_PUBLIC_URL:-https://drive.localhost}" \
  --management-url "${DRIVE_LOGTO_MANAGEMENT_URL:-http://127.0.0.1:3001}"

if [ ! -s "$SECRETS/logto-app-secrets.json" ]; then
  echo "provisioning did not write $SECRETS/logto-app-secrets.json" >&2
  exit 1
fi
rm -f "$BOOTSTRAP"
echo "provisioner app created and Logto reconciled"
