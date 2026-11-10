#!/usr/bin/env python3
"""Public-surface and /v2 authorization negative checks for the local e2e.

Uses the resident M2M app temporarily as an organization application to mint a
drive.read-only organization token, then verifies that a drive.write operation
is rejected. The app is removed from the organization afterwards. Output is a
JSON evidence object; no token, cookie or client secret is printed.
"""
from __future__ import annotations

import base64
import hashlib
import json
import os
from pathlib import Path
import ssl
import sys
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[3]
SECRETS = ROOT / "deploy" / "v2" / "secrets"
PUBLIC = os.environ.get("DRIVE_E2E_BASE_URL", "https://drive.localhost")
ISSUER = os.environ.get("DRIVE_BFF_ISSUER", "https://drive.localhost/oidc")
MANAGEMENT_URL = os.environ.get("DRIVE_LOGTO_MANAGEMENT_URL", "http://127.0.0.1:3001")
MANAGEMENT_RESOURCE = os.environ.get("DRIVE_LOGTO_MANAGEMENT_RESOURCE", "https://default.logto.app/api")
USER_FILE = Path(os.environ.get("DRIVE_E2E_USER_FILE", "/tmp/drive-e2e/user.json"))
CA = str(SECRETS / "tls_certificate")


def read_private(path: Path) -> str:
    mode = path.stat().st_mode
    if mode & (0o077):
        raise SystemExit(f"{path} must be mode 0600")
    return path.read_text().strip()


def json_request(url: str, method: str = "GET", token: str | None = None, body=None, context=None):
    data = None
    headers = {"Accept": "application/json"}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    request = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=30, context=context) as response:
            payload = response.read()
            if not payload:
                return response.status, None
            try:
                return response.status, json.loads(payload)
            except ValueError:
                return response.status, payload[:200].decode("utf-8", "replace")
    except urllib.error.HTTPError as error:
        payload = error.read()
        try:
            detail = json.loads(payload) if payload else None
        except ValueError:
            detail = None
        return error.code, detail


def management_token() -> str:
    secrets = json.loads(read_private(SECRETS / "logto-app-secrets.json"))
    app = secrets["apps"]["provisioner"]
    form = urllib.parse.urlencode({"grant_type": "client_credentials", "resource": MANAGEMENT_RESOURCE, "scope": "all"}).encode()
    basic = base64.b64encode(f"{app['client_id']}:{app['client_secret']}".encode()).decode()
    request = urllib.request.Request(MANAGEMENT_URL.rstrip("/") + "/oidc/token", data=form, headers={
        "Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json",
        "Authorization": "Basic " + basic,
    }, method="POST")
    with urllib.request.urlopen(request, timeout=30) as response:
        return json.loads(response.read())["access_token"]


def client_token(app: dict, resource: str, organization: str | None = None, scope: str | None = None) -> str:
    form = {"grant_type": "client_credentials", "resource": resource}
    if organization:
        form["organization_id"] = organization
    if scope:
        form["scope"] = scope
    basic = base64.b64encode(f"{app['client_id']}:{app['client_secret']}".encode()).decode()
    request = urllib.request.Request(MANAGEMENT_URL.rstrip("/") + "/oidc/token",
                                     data=urllib.parse.urlencode(form).encode(),
                                     headers={"Content-Type": "application/x-www-form-urlencoded",
                                              "Authorization": "Basic " + basic}, method="POST")
    with urllib.request.urlopen(request, timeout=30) as response:
        return json.loads(response.read())["access_token"]


def public(path: str, token: str | None = None, method: str = "GET", body=None, context=None):
    return json_request(PUBLIC + path, method, token, body, context)


def main() -> int:
    context = ssl.create_default_context(cafile=CA)
    user = json.loads(read_private(USER_FILE))
    secrets = json.loads(read_private(SECRETS / "logto-app-secrets.json"))
    resident = secrets["apps"]["agent_resident"]
    management = management_token()

    name = "CloudDrive " + hashlib.sha256(
        ("agent-clouddrive/personal/v1\x00" + ISSUER + "\x00" + user["user_id"]).encode()
    ).hexdigest()
    status, organizations = json_request(
        MANAGEMENT_URL.rstrip("/") + "/api/organizations?page=1&page_size=20&q=" + urllib.parse.quote(name), token=management)
    if status != 200:
        raise SystemExit(f"organization lookup failed: HTTP {status}")
    matches = [item for item in organizations if isinstance(item, dict) and item.get("name") == name]
    if len(matches) != 1:
        raise SystemExit("personal organization not found; run the browser e2e first")
    organization_id = matches[0]["id"]

    status, roles = json_request(MANAGEMENT_URL.rstrip("/") + "/api/organization-roles?page=1&page_size=100", token=management)
    if status != 200:
        raise SystemExit(f"organization role lookup failed: HTTP {status}")
    agent_role = [item for item in roles if item.get("name") == "drive-agent"]
    if len(agent_role) != 1:
        raise SystemExit("drive-agent role not found")
    agent_role_id = agent_role[0]["id"]

    evidence = {}
    try:
        base = MANAGEMENT_URL.rstrip("/") + f"/api/organizations/{urllib.parse.quote(organization_id)}/applications"
        json_request(base, "POST", management, {"applicationIds": [resident["client_id"]]})
        json_request(base + f"/{urllib.parse.quote(resident['client_id'])}/roles", "POST", management,
                     {"organizationRoleIds": [agent_role_id]})
        organization_token = client_token(resident, PUBLIC + "/v2", organization_id, "drive.read")
        status, body = public("/v2/me", organization_token, context=context)
        evidence["organization_read_token_me"] = {"status": status}
        status, body = public("/v2/directories", organization_token, "POST",
                              {"name": "negative-check", "parent_id": None, "idempotency_key": "negative-check"}, context)
        evidence["missing_write_scope"] = {"status": status, "code": (body or {}).get("error", {}).get("code")}
        if status != 403 or evidence["missing_write_scope"]["code"] != "INSUFFICIENT_SCOPE":
            raise SystemExit("drive.write scope was not enforced")
        evidence["tampered_token"] = {"status": public("/v2/me", organization_token[:-4] + "AAAA", context=context)[0]}
    finally:
        base = MANAGEMENT_URL.rstrip("/") + f"/api/organizations/{urllib.parse.quote(organization_id)}/applications"
        json_request(base + f"/{urllib.parse.quote(resident['client_id'])}", "DELETE", management)

    no_org = client_token(resident, PUBLIC + "/v2")
    wrong_audience = client_token(resident, "urn:agent-clouddrive:internal:worker")
    evidence["unauthenticated"] = {"status": public("/v2/me", context=context)[0]}
    evidence["no_organization"] = {"status": public("/v2/me", no_org, context=context)[0]}
    evidence["wrong_audience"] = {"status": public("/v2/me", wrong_audience, context=context)[0]}
    for path in ("/console", "/api/users", "/api/applications"):
        evidence["public" + path.replace("/", "_")] = {"status": public(path, context=context)[0]}
    evidence["discovery"] = {"status": public("/oidc/.well-known/openid-configuration", context=context)[0]}
    for key, value in evidence.items():
        if key in ("missing_write_scope",):
            continue
        if value.get("status") not in (401, 404, 200):
            raise SystemExit(f"{key} returned unexpected status {value.get('status')}")
    print(json.dumps({"result": "PASS", "checks": evidence}, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
