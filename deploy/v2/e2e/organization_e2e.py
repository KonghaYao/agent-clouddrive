#!/usr/bin/env python3
"""Dual-organization isolation and third-party Agent authorization e2e.

Preconditions: browser_e2e.mjs has completed once for each test user, so each
user has a personal Logto organization and one file in that drive.

Checks:
1. The resident M2M application, temporarily added to both organizations, gets
   a drive.read token whose /v2/me principal is the organization principal.
2. Files and search results from one organization are invisible to the other.
3. The third-party `agent_oauth` app completes an authorization-code + PKCE
   flow with consent, then exchanges its refresh token for an organization
   token. The resulting Agent token can read its authorized drive, cannot read
   the other drive, and cannot perform writes (drive.write was not consented).
4. The same refresh token cannot mint a token for an organization the user does
   not belong to.

No token, cookie, secret or authorization code is printed or persisted.
"""
from __future__ import annotations

import base64
import hashlib
import json
import os
from pathlib import Path
import ssl
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import negative_checks as nc  # noqa: E402

ROOT = HERE.parents[2]
PUBLIC = nc.PUBLIC
ISSUER = nc.ISSUER
MANAGEMENT = nc.MANAGEMENT_URL.rstrip("/")
SECRETS = nc.SECRETS
RUNTIME = Path(os.environ.get("DRIVE_E2E_RUNTIME", "/tmp/clouddrive-v2-e2e"))
USER_A = Path(os.environ.get("DRIVE_E2E_USER_A_FILE", str(RUNTIME / "user.json")))
USER_B = Path(os.environ.get("DRIVE_E2E_USER_B_FILE", str(RUNTIME / "user_b.json")))
EVIDENCE_A = Path(os.environ.get("DRIVE_E2E_EVIDENCE_A", str(RUNTIME / "evidence_a.json")))
EVIDENCE_B = Path(os.environ.get("DRIVE_E2E_EVIDENCE_B", str(RUNTIME / "evidence_b.json")))
AGENT_CODE = Path(os.environ.get("DRIVE_E2E_AGENT_CODE_FILE", str(RUNTIME / "agent-code.json")))
CHROME = os.environ.get("DRIVE_E2E_CHROME", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome")
CA = str(SECRETS / "tls_certificate")


def fail(message: str) -> None:
    raise SystemExit("E2E_ORG_FAIL " + message)


def personal_org_name(user: dict) -> str:
    seed = "agent-clouddrive/personal/v1\x00" + ISSUER + "\x00" + user["user_id"]
    return "CloudDrive " + hashlib.sha256(seed.encode()).hexdigest()


def management_json(path: str, method: str = "GET", body=None):
    status, payload = nc.json_request(MANAGEMENT + path, method, MANAGEMENT_TOKEN, body)
    if status not in (200, 201, 204):
        fail(f"management request {method} {path} returned HTTP {status}")
    return status, payload


def find_organization(name: str) -> str:
    query = urllib.parse.quote(name)
    _, payload = management_json(f"/api/organizations?page=1&page_size=20&q={query}")
    matches = [item for item in payload or [] if isinstance(item, dict) and item.get("name") == name]
    if len(matches) != 1:
        fail("personal organization not found; run browser_e2e.mjs for this user first")
    return matches[0]["id"]


def organization_role_id(name: str) -> str:
    _, payload = management_json("/api/organization-roles?page=1&page_size=100")
    matches = [item for item in payload or [] if isinstance(item, dict) and item.get("name") == name]
    if len(matches) != 1:
        fail(f"organization role {name} not found")
    return matches[0]["id"]


def add_application(org_id: str, app_id: str, role_id: str) -> None:
    base = f"/api/organizations/{urllib.parse.quote(org_id)}/applications"
    status, _ = nc.json_request(MANAGEMENT + base, "POST", MANAGEMENT_TOKEN, {"applicationIds": [app_id]})
    if status not in (200, 201, 204, 409, 422):
        fail(f"could not add application to organization: HTTP {status}")
    status, _ = nc.json_request(MANAGEMENT + base + f"/{urllib.parse.quote(app_id)}/roles", "POST",
                                MANAGEMENT_TOKEN, {"organizationRoleIds": [role_id]})
    if status not in (200, 201, 204, 409, 422):
        fail(f"could not assign organization role: HTTP {status}")


def remove_application(org_id: str, app_id: str) -> None:
    base = f"/api/organizations/{urllib.parse.quote(org_id)}/applications"
    nc.json_request(MANAGEMENT + base + f"/{urllib.parse.quote(app_id)}", "DELETE", MANAGEMENT_TOKEN)


def token_request(app: dict, form: dict, context) -> tuple[int, dict]:
    data = urllib.parse.urlencode(form).encode()
    basic = base64.b64encode(f"{app['client_id']}:{app['client_secret']}".encode()).decode()
    request = urllib.request.Request(PUBLIC + "/oidc/token", data=data, headers={
        "Accept": "application/json", "Content-Type": "application/x-www-form-urlencoded",
        "Authorization": "Basic " + basic,
    }, method="POST")
    try:
        with urllib.request.urlopen(request, timeout=30, context=context) as response:
            return response.status, json.loads(response.read())
    except urllib.error.HTTPError as error:
        payload = error.read()
        try:
            detail = json.loads(payload) if payload else {}
        except ValueError:
            detail = {}
        return error.code, {"error": detail.get("error"), "error_description": detail.get("error_description")}


def read_private_json(path: Path) -> dict:
    return json.loads(nc.read_private(path))


def main() -> int:
    context = ssl.create_default_context(cafile=CA)
    user_a = read_private_json(USER_A)
    user_b = read_private_json(USER_B)
    evidence_a = read_private_json(EVIDENCE_A)
    evidence_b = read_private_json(EVIDENCE_B)
    secrets = read_private_json(SECRETS / "logto-app-secrets.json")
    resident = secrets["apps"]["agent_resident"]
    agent = secrets["apps"]["agent_oauth"]
    global MANAGEMENT_TOKEN
    MANAGEMENT_TOKEN = nc.management_token()

    org_a = find_organization(personal_org_name(user_a))
    org_b = find_organization(personal_org_name(user_b))
    if org_a == org_b:
        fail("two users resolved to the same personal organization")
    agent_role = organization_role_id("drive-agent")
    file_a = evidence_a.get("fileId")
    file_b = evidence_b.get("fileId")
    if not file_a or not file_b or file_a == file_b:
        fail("browser evidence is missing distinct file ids")

    checks: dict[str, dict] = {}
    try:
        add_application(org_a, resident["client_id"], agent_role)
        add_application(org_b, resident["client_id"], agent_role)
        token_a = nc.client_token(resident, PUBLIC + "/v2", org_a, "drive.read")
        token_b = nc.client_token(resident, PUBLIC + "/v2", org_b, "drive.read")

        status_a, me_a = nc.public("/v2/me", token_a, context=context)
        status_b, me_b = nc.public("/v2/me", token_b, context=context)
        if status_a != 200 or status_b != 200:
            fail(f"organization token /v2/me failed: {status_a}/{status_b}")
        if me_a.get("id") != evidence_a["login"]["principalId"]:
            fail("resident token did not resolve to user A's drive principal")
        if me_b.get("id") != evidence_b["login"]["principalId"]:
            fail("resident token did not resolve to user B's drive principal")
        if me_a.get("organization_id") != org_a or me_b.get("organization_id") != org_b:
            fail("/v2/me organization binding is wrong")
        if me_a.get("id") == me_b.get("id"):
            fail("two organizations share one drive principal")
        checks["organization_principals"] = {
            "distinct": True, "boundToOrganization": True,
            "a": {"idMatched": True, "organizationMatched": True},
            "b": {"idMatched": True, "organizationMatched": True},
        }

        own_a = nc.public(f"/v2/files/{urllib.parse.quote(file_a)}", token_a, context=context)[0]
        own_b = nc.public(f"/v2/files/{urllib.parse.quote(file_b)}", token_b, context=context)[0]
        cross_b = nc.public(f"/v2/files/{urllib.parse.quote(file_a)}", token_b, context=context)[0]
        cross_a = nc.public(f"/v2/files/{urllib.parse.quote(file_b)}", token_a, context=context)[0]
        if own_a != 200 or own_b != 200:
            fail(f"organization could not read its own file: {own_a}/{own_b}")
        if cross_a != 404 or cross_b != 404:
            fail(f"cross-organization file access was not denied: {cross_a}/{cross_b}")
        checks["file_isolation"] = {
            "own": {"a": own_a, "b": own_b},
            "cross": {"aToBFile": cross_a, "bToAFile": cross_b},
        }

        search_a = nc.public("/v2/search", token_a, "POST",
                             {"query": evidence_a["marker"], "limit": 10}, context)[1]
        search_b = nc.public("/v2/search", token_b, "POST",
                             {"query": evidence_b["marker"], "limit": 10}, context)[1]
        items_a = {item.get("file_id") for item in (search_a or {}).get("items", [])}
        items_b = {item.get("file_id") for item in (search_b or {}).get("items", [])}
        if file_b in items_a or file_a in items_b:
            fail("cross-organization search leaked a file")
        checks["search_isolation"] = {"crossOrganizationHits": False}

        # Third-party Agent: authorization code + consent, then refresh with the
        # selected organization. The code flow cannot mint an organization token
        # directly in Logto, so only the refresh token is used.
        AGENT_CODE.unlink(missing_ok=True)
        env = dict(os.environ)
        env.update({
            "DRIVE_E2E_BASE_URL": PUBLIC,
            "DRIVE_E2E_USER_FILE": str(USER_A),
            "DRIVE_E2E_SECRETS": str(SECRETS),
            "DRIVE_E2E_AGENT_CODE_FILE": str(AGENT_CODE),
            "DRIVE_E2E_CHROME": CHROME,
        })
        subprocess.run(["node", str(HERE / "agent_authorize_e2e.mjs")], env=env, check=True)
        code_data = read_private_json(AGENT_CODE)
        exchanged_status, exchanged = token_request(agent, {
            "grant_type": "authorization_code",
            "code": code_data["code"],
            "redirect_uri": code_data["redirect_uri"],
            "code_verifier": code_data["code_verifier"],
        }, context)
        if exchanged_status != 200 or not exchanged.get("refresh_token"):
            fail(f"agent authorization code exchange failed: HTTP {exchanged_status} {exchanged.get('error')}")
        refresh = exchanged["refresh_token"]

        refresh_status, refreshed = token_request(agent, {
            "grant_type": "refresh_token",
            "refresh_token": refresh,
            "resource": PUBLIC + "/v2",
            "organization_id": org_a,
            "scope": "drive.read",
        }, context)
        if refresh_status != 200 or not refreshed.get("access_token"):
            fail(f"agent organization token refresh failed: HTTP {refresh_status} {refreshed.get('error')}")
        agent_token = refreshed["access_token"]
        refresh2 = refreshed.get("refresh_token", refresh)

        agent_me_status, agent_me = nc.public("/v2/me", agent_token, context=context)
        if agent_me_status != 200:
            fail(f"agent organization token was rejected: HTTP {agent_me_status}")
        if agent_me.get("organization_id") != org_a or agent_me.get("id") != me_a.get("id"):
            fail("agent token was not scoped to the selected organization")
        if agent_me.get("actor_type") != "agent":
            fail("third-party Agent token was projected as a user actor")
        agent_own = nc.public(f"/v2/files/{urllib.parse.quote(file_a)}", agent_token, context=context)[0]
        agent_cross = nc.public(f"/v2/files/{urllib.parse.quote(file_b)}", agent_token, context=context)[0]
        if agent_own != 200 or agent_cross != 404:
            fail(f"agent file authorization is wrong: own={agent_own} cross={agent_cross}")
        agent_write_status, agent_write = nc.public(
            "/v2/directories", agent_token, "POST",
            {"name": "agent-write-check", "parent_id": None, "idempotency_key": "agent-write-check"},
            context)
        if agent_write_status != 403 or (agent_write or {}).get("error", {}).get("code") != "INSUFFICIENT_SCOPE":
            fail(f"agent drive.write was not denied: HTTP {agent_write_status}")
        checks["third_party_agent"] = {
            "consent": bool(code_data.get("consent_clicked")),
            "organizationToken": {"organizationMatched": True, "principalMatched": True, "actorType": agent_me.get("actor_type")},
            "fileAccess": {"own": agent_own, "cross": agent_cross},
            "writeDenied": {"status": agent_write_status, "code": agent_write.get("error", {}).get("code")},
        }

        # A user cannot mint an organization token for an organization they do
        # not belong to. Logto may reject the refresh outright; if it issues a
        # token, /v2 must still reject it for lack of organization context.
        cross_status, cross = token_request(agent, {
            "grant_type": "refresh_token",
            "refresh_token": refresh2,
            "resource": PUBLIC + "/v2",
            "organization_id": org_b,
            "scope": "drive.read",
        }, context)
        if cross_status == 200 and cross.get("access_token"):
            rejected = nc.public("/v2/me", cross["access_token"], context=context)[0]
            if rejected != 401:
                fail(f"foreign organization token was accepted: HTTP {rejected}")
            checks["foreign_organization"] = {"tokenIssued": True, "apiStatus": rejected}
        elif cross_status in (400, 401, 403):
            checks["foreign_organization"] = {"tokenIssued": False, "status": cross_status}
        else:
            fail(f"foreign organization refresh returned unexpected HTTP {cross_status}")
    finally:
        remove_application(org_a, resident["client_id"])
        remove_application(org_b, resident["client_id"])
        AGENT_CODE.unlink(missing_ok=True)

    print(json.dumps({"result": "PASS", "checks": checks}, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
