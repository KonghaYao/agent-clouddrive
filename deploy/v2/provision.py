#!/usr/bin/env python3
"""Idempotent Logto OSS v1.46.0 bootstrap for Agent CloudDrive 2.0.

Verified against Logto v1.46.0 source (packages/core/src/routes and
packages/schemas/src at tag v1.46.0), not against a newer Cloud API snapshot.

Organization template
---------------------
Logto v1.46.0 has no standalone organization-template entity and no
`/api/organization-template` endpoint. The template is the tenant-wide set of
organization roles, organization scopes, and role-scope assignments managed by:

  GET/POST  /api/organization-scopes
  GET/POST  /api/organization-roles
  GET/PUT   /api/organization-roles/{id}/scopes
  GET/PUT   /api/organization-roles/{id}/resource-scopes

Every organization created later inherits these roles and permissions. This
script reconciles that role/scope model, which is the closest idempotent
implementation of the template for this version.

Application secrets
-------------------
In v1.46.0 a newly created confidential application does not return a usable
`secret`; the API creates an internal placeholder and a "Default secret" row.
Provisioning therefore calls `POST /api/applications/{id}/secrets` with a
deterministic name and writes the returned value to a 0600 file. Secret values
are never printed.

The script does not create users, passwords, or organizations. Bootstrap
Management API credentials are read from env or 0600 files.
"""
from __future__ import annotations

import argparse
import base64
import json
import os
from dataclasses import dataclass, field
from pathlib import Path
import re
import ssl
import stat
import sys
from typing import Any, Iterable, Sequence
import urllib.error
import urllib.parse
import urllib.request

HERE = Path(__file__).resolve().parent
DEFAULT_REALM = HERE.parent / "compose" / "keycloak" / "clouddrive-realm.template.json"
DEFAULT_PUBLIC_URL = "https://drive.example.com"
DEFAULT_MANAGEMENT_RESOURCE = "https://default.logto.app/api"
DEFAULT_INTERNAL_AUDIENCE = "urn:agent-clouddrive:internal:worker"
DEFAULT_TENANT_ID = "default"
HOST_PATTERN = re.compile(r"^[a-z0-9](?:[a-z0-9._-]{0,251}[a-z0-9])?$")


def load_dotenv(path: Path = HERE / ".env") -> None:
    """Load deploy/v2/.env for non-secret deployment settings.

    Existing process environment wins, so CI/operators can override any value.
    The file is 0600 when created by setup.py; no value is ever printed.
    """
    if not path.is_file():
        return
    for line in path.read_text().splitlines():
        stripped = line.strip()
        if not stripped or stripped.startswith("#") or "=" not in stripped:
            continue
        key, value = stripped.split("=", 1)
        key = key.strip()
        if not key or not (key[0].isalpha() or key[0] == "_"):
            continue
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        os.environ.setdefault(key, value)
APP_SECRET_NAME = "clouddrive-v2"
MANAGEMENT_ROLE_NAME = "Logto Management API access"
APP_MARKER = "clouddrive_app"

DRIVE_SCOPE_DESCRIPTIONS = {
    "drive.read": "Read files, versions, search results and evidence anchors",
    "drive.write": "Upload and modify files",
    "drive.delete": "Move files to the drive trash",
    "drive.restore": "Restore files from the drive trash",
    "drive.convert": "Request parsing or conversion for a file version",
    "drive.share.request": "Request or create a share for a file",
    "drive.feedback": "Submit relevance feedback for search results",
}

ORG_SCOPE_DESCRIPTIONS = {
    "drive.manage": "Manage drive settings and lifecycle",
    "drive.member.manage": "Invite, remove and change drive members",
    "drive.share.manage": "Create and revoke file and folder shares",
}

INTERNAL_SCOPE_DESCRIPTIONS = {
    "worker.job.claim": "Claim a parse or indexing job",
    "worker.job.complete": "Complete or fail a claimed job",
    "worker.file.read": "Read the exact file version bound to a job",
}


class ProvisionError(RuntimeError):
    """A safe, user-facing provisioning error that never contains a token."""


@dataclass(frozen=True)
class DesiredApp:
    key: str
    name: str
    type: str
    description: str
    redirect_uris: tuple[str, ...] = ()
    post_logout_redirect_uris: tuple[str, ...] = ()
    is_third_party: bool = False
    custom_client_metadata: dict[str, Any] = field(default_factory=dict)


@dataclass(frozen=True)
class DesiredRole:
    name: str
    description: str
    type: str
    org_scopes: tuple[str, ...]
    resource_scopes: tuple[str, ...]


@dataclass(frozen=True)
class DesiredState:
    public_url: str
    drive_scopes: tuple[str, ...]
    org_scopes: tuple[str, ...]
    internal_audience: str
    internal_scopes: tuple[str, ...]
    token_ttl: int
    apps: tuple[DesiredApp, ...]
    roles: tuple[DesiredRole, ...]
    agent_consent_resource_scopes: tuple[str, ...]
    agent_consent_user_scopes: tuple[str, ...]

    @property
    def public_indicator(self) -> str:
        return self.public_url.rstrip("/") + "/v2"


def _present(names: Sequence[str], available: Sequence[str]) -> tuple[str, ...]:
    available_set = set(available)
    return tuple(name for name in names if name in available_set)


def build_desired_state(
    public_url: str,
    drive_scopes: Sequence[str],
    internal_audience: str = DEFAULT_INTERNAL_AUDIENCE,
    agent_redirect_uri: str | None = None,
    token_ttl: int = 300,
) -> DesiredState:
    public_url = public_url.rstrip("/")
    drive_scopes = tuple(drive_scopes)
    if not drive_scopes:
        raise ProvisionError("at least one drive scope is required")
    for scope in drive_scopes:
        if not scope or any(character.isspace() for character in scope):
            raise ProvisionError(f"invalid drive scope name: {scope!r}")
    org_scopes = tuple(ORG_SCOPE_DESCRIPTIONS)
    internal_scopes = tuple(INTERNAL_SCOPE_DESCRIPTIONS)
    agent_redirect_uri = agent_redirect_uri or public_url + "/drive/agent/callback"

    refresh_metadata = {"alwaysIssueRefreshToken": True, "rotateRefreshToken": True}
    apps = (
        DesiredApp(
            key="web",
            name="Agent CloudDrive Web",
            type="Traditional",
            description="First-party CloudDrive web app and BFF",
            redirect_uris=(public_url + "/drive/auth/callback",),
            post_logout_redirect_uris=(public_url + "/drive/",),
            custom_client_metadata=refresh_metadata,
        ),
        DesiredApp(
            key="agent_oauth",
            name="Agent CloudDrive Agent (third-party OAuth)",
            type="Traditional",
            description="Third-party interactive Agent OAuth client",
            redirect_uris=(agent_redirect_uri,),
            post_logout_redirect_uris=(public_url + "/drive/",),
            is_third_party=True,
            custom_client_metadata=refresh_metadata,
        ),
        # The resident Agent is not granted any global drive scope. When a
        # resident Agent is authorized for a specific drive (organization), the
        # BFF/management service adds it as an organization application and
        # assigns the drive-agent organization role. That per-drive grant is
        # deliberately not bootstrapped here because no organizations exist
        # until the first personal drive is created.
        DesiredApp(
            key="agent_resident",
            name="Agent CloudDrive Resident Agent",
            type="MachineToMachine",
            description="Resident Agent M2M client, assigned per drive organization",
        ),
        DesiredApp(
            key="provisioner",
            name="Agent CloudDrive Provisioner",
            type="MachineToMachine",
            description="M2M client with Logto Management API access for provisioning",
        ),
    )

    owner_resource_scopes = tuple(drive_scopes)
    editor_resource_scopes = tuple(drive_scopes)
    viewer_resource_scopes = _present(("drive.read", "drive.feedback"), drive_scopes)
    agent_resource_scopes = _present(("drive.read", "drive.convert"), drive_scopes)

    # These four roles are the v1.46 organization template for both personal
    # and team drives. Personal drives are organizations too; the BFF assigns
    # drive-owner to the Logto sub on first provisioning and drive-editor or
    # drive-viewer to invited members. Team drives use the same template.
    roles = (
        DesiredRole(
            name="drive-owner",
            description="Personal or team drive owner",
            type="User",
            org_scopes=org_scopes,
            resource_scopes=owner_resource_scopes,
        ),
        DesiredRole(
            name="drive-editor",
            description="Drive editor",
            type="User",
            org_scopes=_present(("drive.share.manage",), org_scopes),
            resource_scopes=editor_resource_scopes,
        ),
        DesiredRole(
            name="drive-viewer",
            description="Drive reader",
            type="User",
            org_scopes=(),
            resource_scopes=viewer_resource_scopes,
        ),
        DesiredRole(
            name="drive-agent",
            description="Machine Agent restricted to an assigned drive organization",
            type="MachineToMachine",
            org_scopes=(),
            resource_scopes=agent_resource_scopes,
        ),
    )

    return DesiredState(
        public_url=public_url,
        drive_scopes=drive_scopes,
        org_scopes=org_scopes,
        internal_audience=internal_audience,
        internal_scopes=internal_scopes,
        token_ttl=token_ttl,
        apps=apps,
        roles=roles,
        agent_consent_resource_scopes=tuple(drive_scopes),
        agent_consent_user_scopes=(
            "profile",
            "email",
            "urn:logto:scope:organizations",
            "urn:logto:scope:organization_roles",
        ),
    )


def load_drive_scopes(realm_file: Path) -> tuple[str, ...]:
    """Derive drive.* scopes from the existing v1 Keycloak realm template."""
    try:
        realm = json.loads(realm_file.read_text())
    except FileNotFoundError as error:
        raise ProvisionError(f"Keycloak realm file not found: {realm_file}") from error
    except json.JSONDecodeError as error:
        raise ProvisionError(f"Keycloak realm file is not valid JSON: {realm_file}") from error
    names: list[str] = []
    for scope in realm.get("clientScopes", []):
        name = scope.get("name") if isinstance(scope, dict) else None
        if isinstance(name, str) and name.startswith("drive.") and name not in names:
            names.append(name)
    if not names:
        raise ProvisionError(f"no drive.* client scopes found in {realm_file}")
    return tuple(names)


def _safe_error_detail(raw: bytes) -> str:
    try:
        data = json.loads(raw.decode("utf-8", "replace"))
    except (ValueError, UnicodeError):
        return ""
    if not isinstance(data, dict):
        return ""
    parts: list[str] = []
    for key in ("code", "error", "error_description", "message"):
        value = data.get(key)
        if isinstance(value, str) and value:
            parts.append(f"{key}={value[:200]}")
    return " (" + ", ".join(parts) + ")" if parts else ""


class ManagementAPI:
    """Small stdlib client for the Logto v1.46.0 Management API."""

    def __init__(self, base_url: str, token: str, timeout: float = 30, ca_file: Path | None = None):
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.timeout = timeout
        self.context = ssl.create_default_context(cafile=str(ca_file) if ca_file else None)

    def _request(self, method: str, path: str, body: Any | None = None) -> Any:
        url = self.base_url + path
        data = None
        headers = {"Accept": "application/json", "Authorization": "Bearer " + self.token}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        request = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(request, timeout=self.timeout, context=self.context) as response:
                payload = response.read()
                if not payload or response.headers.get_content_type() != "application/json":
                    # Some v1.46 relation endpoints return 201 with "Created" text.
                    return None
                try:
                    return json.loads(payload)
                except ValueError as error:
                    raise ProvisionError(
                        f"{method} {path} returned invalid JSON"
                    ) from error
        except urllib.error.HTTPError as error:
            detail = _safe_error_detail(error.read())
            raise ProvisionError(f"{method} {path} failed with HTTP {error.code}{detail}") from None
        except urllib.error.URLError as error:
            raise ProvisionError(f"{method} {path} failed: {error.reason}") from None

    def _list(self, path: str, page_size: int = 100) -> list[dict[str, Any]]:
        results: list[dict[str, Any]] = []
        for page in range(1, 101):
            separator = "&" if "?" in path else "?"
            page_path = f"{path}{separator}page={page}&page_size={page_size}"
            data = self._request("GET", page_path)
            if data is None:
                return results
            if not isinstance(data, list):
                raise ProvisionError(f"GET {path} did not return a list")
            results.extend(item for item in data if isinstance(item, dict))
            if len(data) < page_size:
                return results
        raise ProvisionError(f"GET {path} exceeded 100 pages")

    # API resources -----------------------------------------------------
    def list_resources(self) -> list[dict[str, Any]]:
        return self._list("/api/resources?includeScopes=true")

    def create_resource(self, name: str, indicator: str, access_token_ttl: int) -> dict[str, Any]:
        return self._request("POST", "/api/resources", {
            "name": name,
            "indicator": indicator,
            "accessTokenTtl": access_token_ttl,
        })

    def update_resource(self, resource_id: str, body: dict[str, Any]) -> dict[str, Any]:
        return self._request("PATCH", f"/api/resources/{resource_id}", body)

    def create_resource_scope(self, resource_id: str, name: str, description: str) -> dict[str, Any]:
        return self._request("POST", f"/api/resources/{resource_id}/scopes", {
            "name": name,
            "description": description,
        })

    def update_resource_scope(self, resource_id: str, scope_id: str, description: str) -> dict[str, Any]:
        return self._request("PATCH", f"/api/resources/{resource_id}/scopes/{scope_id}", {
            "description": description,
        })

    # Applications ------------------------------------------------------
    def list_applications(self) -> list[dict[str, Any]]:
        return self._list("/api/applications")

    def create_application(self, body: dict[str, Any]) -> dict[str, Any]:
        return self._request("POST", "/api/applications", body)

    def update_application(self, application_id: str, body: dict[str, Any]) -> dict[str, Any]:
        return self._request("PATCH", f"/api/applications/{application_id}", body)

    def list_application_secrets(self, application_id: str) -> list[dict[str, Any]]:
        data = self._request("GET", f"/api/applications/{application_id}/secrets")
        return data if isinstance(data, list) else []

    def create_application_secret(self, application_id: str, name: str) -> dict[str, Any]:
        return self._request("POST", f"/api/applications/{application_id}/secrets", {"name": name})

    # Global M2M roles --------------------------------------------------
    def list_roles(self) -> list[dict[str, Any]]:
        return self._list("/api/roles")

    def create_role(self, body: dict[str, Any]) -> dict[str, Any]:
        return self._request("POST", "/api/roles", body)

    def list_role_scopes(self, role_id: str) -> list[dict[str, Any]]:
        data = self._request("GET", f"/api/roles/{role_id}/scopes")
        return data if isinstance(data, list) else []

    def add_role_scopes(self, role_id: str, scope_ids: Sequence[str]) -> Any:
        return self._request("POST", f"/api/roles/{role_id}/scopes", {"scopeIds": list(scope_ids)})

    def list_application_roles(self, application_id: str) -> list[dict[str, Any]]:
        return self._list(f"/api/applications/{application_id}/roles")

    def assign_application_roles(self, application_id: str, role_ids: Sequence[str]) -> Any:
        return self._request("POST", f"/api/applications/{application_id}/roles", {
            "roleIds": list(role_ids),
        })

    # Organization template --------------------------------------------
    def list_organization_scopes(self) -> list[dict[str, Any]]:
        return self._list("/api/organization-scopes")

    def create_organization_scope(self, name: str, description: str) -> dict[str, Any]:
        return self._request("POST", "/api/organization-scopes", {
            "name": name,
            "description": description,
        })

    def update_organization_scope(self, scope_id: str, description: str) -> dict[str, Any]:
        return self._request("PATCH", f"/api/organization-scopes/{scope_id}", {
            "description": description,
        })

    def list_organization_roles(self) -> list[dict[str, Any]]:
        return self._list("/api/organization-roles")

    def create_organization_role(self, body: dict[str, Any]) -> dict[str, Any]:
        return self._request("POST", "/api/organization-roles", body)

    def update_organization_role(self, role_id: str, body: dict[str, Any]) -> dict[str, Any]:
        return self._request("PATCH", f"/api/organization-roles/{role_id}", body)

    def list_organization_role_scopes(self, role_id: str) -> list[dict[str, Any]]:
        return self._list(f"/api/organization-roles/{role_id}/scopes")

    def replace_organization_role_scopes(self, role_id: str, scope_ids: Sequence[str]) -> Any:
        return self._request("PUT", f"/api/organization-roles/{role_id}/scopes", {
            "organizationScopeIds": list(scope_ids),
        })

    def list_organization_role_resource_scopes(self, role_id: str) -> list[dict[str, Any]]:
        return self._list(f"/api/organization-roles/{role_id}/resource-scopes")

    def replace_organization_role_resource_scopes(self, role_id: str, scope_ids: Sequence[str]) -> Any:
        return self._request("PUT", f"/api/organization-roles/{role_id}/resource-scopes", {
            "scopeIds": list(scope_ids),
        })

    # Third-party consent ----------------------------------------------
    def get_user_consent_scopes(self, application_id: str) -> dict[str, Any]:
        data = self._request("GET", f"/api/applications/{application_id}/user-consent-scopes")
        return data if isinstance(data, dict) else {}

    def assign_user_consent_scopes(self, application_id: str, body: dict[str, Any]) -> Any:
        return self._request("POST", f"/api/applications/{application_id}/user-consent-scopes", body)


def fetch_issuer(endpoint: str, timeout: float = 30, ca_file: Path | None = None) -> str:
    """Read the OIDC issuer from the internal endpoint (no token required)."""
    discovery_url = endpoint.rstrip("/") + "/oidc/.well-known/openid-configuration"
    request = urllib.request.Request(discovery_url, headers={"Accept": "application/json"})
    context = ssl.create_default_context(cafile=str(ca_file) if ca_file else None)
    try:
        with urllib.request.urlopen(request, timeout=timeout, context=context) as response:
            payload = response.read()
    except urllib.error.HTTPError as error:
        detail = _safe_error_detail(error.read())
        raise ProvisionError(f"OIDC discovery failed with HTTP {error.code}{detail}") from None
    except urllib.error.URLError as error:
        raise ProvisionError(f"OIDC discovery failed: {error.reason}") from None
    try:
        data = json.loads(payload)
    except ValueError as error:
        raise ProvisionError("OIDC discovery returned invalid JSON") from error
    issuer = data.get("issuer") if isinstance(data, dict) else None
    if not isinstance(issuer, str) or not issuer:
        raise ProvisionError("OIDC discovery did not contain an issuer")
    return issuer.rstrip("/")


def fetch_management_token(
    endpoint: str,
    client_id: str,
    client_secret: str,
    resource: str,
    timeout: float = 30,
    ca_file: Path | None = None,
) -> str:
    token_url = endpoint.rstrip("/") + "/oidc/token"
    form = urllib.parse.urlencode({
        "grant_type": "client_credentials",
        "resource": resource,
        "scope": "all",
    }).encode("utf-8")
    basic = base64.b64encode(f"{client_id}:{client_secret}".encode("utf-8")).decode("ascii")
    request = urllib.request.Request(token_url, data=form, headers={
        "Accept": "application/json",
        "Authorization": "Basic " + basic,
        "Content-Type": "application/x-www-form-urlencoded",
    }, method="POST")
    context = ssl.create_default_context(cafile=str(ca_file) if ca_file else None)
    try:
        with urllib.request.urlopen(request, timeout=timeout, context=context) as response:
            payload = response.read()
    except urllib.error.HTTPError as error:
        detail = _safe_error_detail(error.read())
        raise ProvisionError(f"token request failed with HTTP {error.code}{detail}") from None
    except urllib.error.URLError as error:
        raise ProvisionError(f"token request failed: {error.reason}") from None
    try:
        data = json.loads(payload)
    except ValueError as error:
        raise ProvisionError("token response was not valid JSON") from error
    token = data.get("access_token") if isinstance(data, dict) else None
    if not isinstance(token, str) or not token:
        raise ProvisionError("token response did not contain access_token")
    return token


def read_private_file(path: Path, label: str) -> str:
    if not path.is_file():
        raise ProvisionError(f"{label} file not found: {path}")
    mode = path.stat().st_mode
    if mode & (stat.S_IRWXG | stat.S_IRWXO):
        raise ProvisionError(f"{label} file must be mode 0600 (group/other access is not allowed): {path}")
    value = path.read_text().strip()
    if not value:
        raise ProvisionError(f"{label} file is empty: {path}")
    return value


def resolve_management_auth(args: argparse.Namespace) -> tuple[str, Any]:
    token = args.management_token or os.environ.get("LOGTO_MANAGEMENT_TOKEN")
    token_file = args.management_token_file or os.environ.get("LOGTO_MANAGEMENT_TOKEN_FILE")
    if not token and token_file:
        token = read_private_file(Path(token_file), "Management API token")
    if token:
        return "token", token

    client_id = args.bootstrap_client_id or os.environ.get("LOGTO_MANAGEMENT_CLIENT_ID")
    client_secret = args.bootstrap_client_secret or os.environ.get("LOGTO_MANAGEMENT_CLIENT_SECRET")
    credentials_file = args.bootstrap_credentials_file or os.environ.get("LOGTO_MANAGEMENT_CREDENTIALS_FILE")
    secret_file = args.bootstrap_client_secret_file or os.environ.get("LOGTO_MANAGEMENT_CLIENT_SECRET_FILE")
    if credentials_file:
        try:
            data = json.loads(read_private_file(Path(credentials_file), "Management API credentials"))
        except ValueError as error:
            raise ProvisionError("Management API credentials file must be JSON") from error
        if not isinstance(data, dict):
            raise ProvisionError("Management API credentials file must contain a JSON object")
        client_id = client_id or data.get("client_id") or data.get("app_id")
        client_secret = client_secret or data.get("client_secret") or data.get("secret")
    if not client_secret and secret_file:
        client_secret = read_private_file(Path(secret_file), "Management API client secret")
    if not client_id or not client_secret:
        raise ProvisionError(
            "Management API credentials are required: set LOGTO_MANAGEMENT_CLIENT_ID and "
            "LOGTO_MANAGEMENT_CLIENT_SECRET, or LOGTO_MANAGEMENT_CREDENTIALS_FILE, or "
            "LOGTO_MANAGEMENT_TOKEN"
        )
    return "client_credentials", (client_id, client_secret)


def _find(records: Iterable[dict[str, Any]], key: str, value: Any) -> dict[str, Any] | None:
    matches = [record for record in records if record.get(key) == value]
    if len(matches) > 1:
        raise ProvisionError(f"multiple Logto records have {key}={value!r}; refusing to guess")
    return matches[0] if matches else None


def _app_marker(application: dict[str, Any]) -> str | None:
    custom_data = application.get("customData")
    if not isinstance(custom_data, dict):
        return None
    marker = custom_data.get(APP_MARKER)
    return marker if isinstance(marker, str) else None


def _find_application(
    applications: Sequence[dict[str, Any]], desired: DesiredApp
) -> dict[str, Any] | None:
    marked = [app for app in applications if _app_marker(app) == desired.key]
    if len(marked) > 1:
        raise ProvisionError(f"multiple applications carry the marker {desired.key!r}")
    if marked:
        return marked[0]
    named = [app for app in applications if app.get("name") == desired.name]
    if len(named) > 1:
        raise ProvisionError(f"multiple applications are named {desired.name!r}")
    if named:
        if named[0].get("type") != desired.type:
            raise ProvisionError(
                f"application {desired.name!r} exists with type {named[0].get('type')!r}, "
                f"expected {desired.type!r}"
            )
        return named[0]
    return None


def _application_payload(desired: DesiredApp) -> dict[str, Any]:
    body: dict[str, Any] = {
        "name": desired.name,
        "description": desired.description,
        "type": desired.type,
        "oidcClientMetadata": {
            "redirectUris": list(desired.redirect_uris),
            "postLogoutRedirectUris": list(desired.post_logout_redirect_uris),
        },
        "customClientMetadata": dict(desired.custom_client_metadata),
        "customData": {APP_MARKER: desired.key, "clouddrive_version": "2"},
    }
    if desired.is_third_party:
        body["isThirdParty"] = True
    return body


def _application_patch(desired: DesiredApp, existing: dict[str, Any]) -> dict[str, Any] | None:
    oidc = existing.get("oidcClientMetadata") or {}
    if not isinstance(oidc, dict):
        oidc = {}
    custom = existing.get("customClientMetadata") or {}
    if not isinstance(custom, dict):
        custom = {}
    custom_data = existing.get("customData") or {}
    if not isinstance(custom_data, dict):
        custom_data = {}

    drift = (
        existing.get("name") != desired.name
        or existing.get("description") != desired.description
        or list(oidc.get("redirectUris") or []) != list(desired.redirect_uris)
        or list(oidc.get("postLogoutRedirectUris") or []) != list(desired.post_logout_redirect_uris)
        or any(custom.get(key) != value for key, value in desired.custom_client_metadata.items())
        or custom_data.get(APP_MARKER) != desired.key
        or custom_data.get("clouddrive_version") != "2"
    )
    if not drift:
        return None
    return {
        "name": desired.name,
        "description": desired.description,
        "oidcClientMetadata": {
            "redirectUris": list(desired.redirect_uris),
            "postLogoutRedirectUris": list(desired.post_logout_redirect_uris),
        },
        "customClientMetadata": dict(desired.custom_client_metadata),
        "customData": {APP_MARKER: desired.key, "clouddrive_version": "2"},
    }


def ensure_resource(
    api: ManagementAPI,
    name: str,
    indicator: str,
    token_ttl: int,
    scopes: dict[str, str],
    changes: list[str],
) -> tuple[dict[str, Any], dict[str, dict[str, Any]]]:
    resources = api.list_resources()
    existing = _find(resources, "indicator", indicator)
    if existing is None:
        created = api.create_resource(name, indicator, token_ttl)
        created["scopes"] = created.get("scopes") or []
        changes.append(f"create API resource {indicator}")
        existing = created
    else:
        if existing.get("name") != name or existing.get("accessTokenTtl") != token_ttl:
            api.update_resource(existing["id"], {"name": name, "accessTokenTtl": token_ttl})
            existing = dict(existing)
            existing["name"] = name
            existing["accessTokenTtl"] = token_ttl
            changes.append(f"update API resource {indicator}")

    scope_map = {
        scope["name"]: scope
        for scope in existing.get("scopes", [])
        if isinstance(scope, dict) and isinstance(scope.get("name"), str)
    }
    for scope_name, description in scopes.items():
        current = scope_map.get(scope_name)
        if current is None:
            current = api.create_resource_scope(existing["id"], scope_name, description)
            scope_map[scope_name] = current
            changes.append(f"create scope {scope_name} on {indicator}")
        elif description and current.get("description") != description:
            api.update_resource_scope(existing["id"], current["id"], description)
            current = dict(current)
            current["description"] = description
            scope_map[scope_name] = current
            changes.append(f"update scope {scope_name} on {indicator}")
    return existing, scope_map


def ensure_application(
    api: ManagementAPI,
    desired: DesiredApp,
    applications: list[dict[str, Any]],
    changes: list[str],
) -> dict[str, Any]:
    existing = _find_application(applications, desired)
    if existing is None:
        created = api.create_application(_application_payload(desired))
        applications.append(created)
        changes.append(f"create application {desired.name} ({desired.type})")
        return created
    if existing.get("type") != desired.type:
        raise ProvisionError(
            f"application {desired.name!r} has type {existing.get('type')!r}, expected {desired.type!r}"
        )
    if bool(existing.get("isThirdParty")) != desired.is_third_party:
        raise ProvisionError(
            f"application {desired.name!r} has isThirdParty={existing.get('isThirdParty')!r}; "
            "this property cannot be changed by PATCH"
        )
    patch = _application_patch(desired, existing)
    if patch is not None:
        updated = api.update_application(existing["id"], patch)
        # PATCH responses may omit fields; keep identity and marker deterministic.
        merged = dict(existing)
        merged.update(updated or {})
        merged["customData"] = patch["customData"]
        for index, application in enumerate(applications):
            if application.get("id") == existing["id"]:
                applications[index] = merged
                break
        changes.append(f"update application {desired.name} ({desired.type})")
        return merged
    return existing


def ensure_organization_scope(
    api: ManagementAPI,
    scopes: list[dict[str, Any]],
    name: str,
    description: str,
    changes: list[str],
) -> dict[str, Any]:
    existing = _find(scopes, "name", name)
    if existing is None:
        created = api.create_organization_scope(name, description)
        scopes.append(created)
        changes.append(f"create organization scope {name}")
        return created
    if existing.get("description") != description:
        updated = api.update_organization_scope(existing["id"], description)
        merged = dict(existing)
        merged.update(updated or {})
        merged["description"] = description
        for index, scope in enumerate(scopes):
            if scope.get("id") == existing["id"]:
                scopes[index] = merged
                break
        changes.append(f"update organization scope {name}")
        return merged
    return existing


def ensure_organization_role(
    api: ManagementAPI,
    desired: DesiredRole,
    roles: list[dict[str, Any]],
    org_scope_ids: dict[str, str],
    resource_scope_ids: dict[str, str],
    changes: list[str],
) -> dict[str, Any]:
    existing = _find(roles, "name", desired.name)
    desired_org_ids = [org_scope_ids[name] for name in desired.org_scopes]
    desired_resource_ids = [resource_scope_ids[name] for name in desired.resource_scopes]
    if existing is None:
        created = api.create_organization_role({
            "name": desired.name,
            "description": desired.description,
            "type": desired.type,
            "organizationScopeIds": desired_org_ids,
            "resourceScopeIds": desired_resource_ids,
        })
        roles.append(created)
        changes.append(f"create organization role {desired.name} ({desired.type})")
        existing = created
    else:
        if existing.get("type") != desired.type:
            raise ProvisionError(
                f"organization role {desired.name!r} has type {existing.get('type')!r}, "
                f"expected {desired.type!r}"
            )
        if existing.get("description") != desired.description:
            updated = api.update_organization_role(existing["id"], {"description": desired.description})
            merged = dict(existing)
            merged.update(updated or {})
            merged["description"] = desired.description
            for index, role in enumerate(roles):
                if role.get("id") == existing["id"]:
                    roles[index] = merged
                    break
            changes.append(f"update organization role {desired.name}")
            existing = merged

    current_org_ids = {scope.get("id") for scope in api.list_organization_role_scopes(existing["id"])}
    if current_org_ids != set(desired_org_ids):
        api.replace_organization_role_scopes(existing["id"], desired_org_ids)
        changes.append(f"replace organization scopes for role {desired.name}")

    current_resource_ids = {
        scope.get("id") for scope in api.list_organization_role_resource_scopes(existing["id"])
    }
    if current_resource_ids != set(desired_resource_ids):
        api.replace_organization_role_resource_scopes(existing["id"], desired_resource_ids)
        changes.append(f"replace API resource scopes for role {desired.name}")
    return existing


def ensure_management_role(
    api: ManagementAPI,
    resources: Sequence[dict[str, Any]],
    management_indicator: str,
    provisioner: dict[str, Any],
    changes: list[str],
) -> dict[str, Any]:
    management_resource = _find(resources, "indicator", management_indicator)
    if management_resource is None:
        raise ProvisionError(
            f"Management API resource {management_indicator!r} was not found. "
            "The bootstrap token must belong to the Logto default tenant and the database seed must have completed."
        )
    all_scope = _find(management_resource.get("scopes", []), "name", "all")
    if all_scope is None:
        raise ProvisionError(f"Management API resource {management_indicator!r} has no 'all' scope")

    roles = api.list_roles()
    role = _find(roles, "name", MANAGEMENT_ROLE_NAME)
    if role is None:
        role = api.create_role({
            "name": MANAGEMENT_ROLE_NAME,
            "description": "Grants access to the Logto Management API",
            "type": "MachineToMachine",
            "scopeIds": [all_scope["id"]],
        })
        changes.append(f"create global M2M role {MANAGEMENT_ROLE_NAME}")
    elif role.get("type") != "MachineToMachine":
        raise ProvisionError(f"global role {MANAGEMENT_ROLE_NAME!r} exists but is not MachineToMachine")
    else:
        current_scope_ids = {scope.get("id") for scope in api.list_role_scopes(role["id"])}
        if all_scope["id"] not in current_scope_ids:
            api.add_role_scopes(role["id"], [all_scope["id"]])
            changes.append(f"grant Management API scope to role {MANAGEMENT_ROLE_NAME}")

    assigned = {item.get("id") for item in api.list_application_roles(provisioner["id"])}
    if role["id"] not in assigned:
        api.assign_application_roles(provisioner["id"], [role["id"]])
        changes.append(f"assign {MANAGEMENT_ROLE_NAME} to {provisioner['name']}")
    return role


def ensure_consent_scopes(
    api: ManagementAPI,
    state: DesiredState,
    agent: dict[str, Any],
    resource_scope_ids: dict[str, str],
    changes: list[str],
) -> None:
    current = api.get_user_consent_scopes(agent["id"])
    existing_resource_ids: set[str] = set()
    for group in current.get("organizationResourceScopes", []) or []:
        if isinstance(group, dict):
            for scope in group.get("scopes", []) or []:
                if isinstance(scope, dict) and isinstance(scope.get("id"), str):
                    existing_resource_ids.add(scope["id"])
    existing_user_scopes = {
        value for value in current.get("userScopes", []) or [] if isinstance(value, str)
    }
    missing_resource_ids = [
        resource_scope_ids[name]
        for name in state.agent_consent_resource_scopes
        if resource_scope_ids[name] not in existing_resource_ids
    ]
    missing_user_scopes = [
        scope for scope in state.agent_consent_user_scopes if scope not in existing_user_scopes
    ]
    if not missing_resource_ids and not missing_user_scopes:
        return
    body: dict[str, Any] = {}
    if missing_resource_ids:
        body["organizationResourceScopes"] = missing_resource_ids
    if missing_user_scopes:
        body["userScopes"] = missing_user_scopes
    api.assign_user_consent_scopes(agent["id"], body)
    changes.append(f"add third-party consent scopes for {agent['name']}")


def _read_secrets_file(path: Path) -> dict[str, Any]:
    if not path.exists():
        return {"version": 1, "apps": {}}
    mode = path.stat().st_mode
    if mode & (stat.S_IRWXG | stat.S_IRWXO):
        raise ProvisionError(f"secrets file must be mode 0600: {path}")
    try:
        data = json.loads(path.read_text())
    except ValueError as error:
        raise ProvisionError(f"secrets file is not valid JSON: {path}") from error
    if not isinstance(data, dict):
        raise ProvisionError(f"secrets file must contain a JSON object: {path}")
    data.setdefault("version", 1)
    data.setdefault("apps", {})
    if not isinstance(data["apps"], dict):
        raise ProvisionError(f"secrets file has an invalid apps object: {path}")
    return data


def _write_secrets_file(path: Path, data: dict[str, Any]) -> None:
    created_parent = not path.parent.exists()
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    if created_parent:
        path.parent.chmod(0o700)
    temporary = path.with_name(path.name + ".tmp")
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(descriptor, "w") as handle:
        handle.write(json.dumps(data, indent=2, sort_keys=True) + "\n")
    temporary.chmod(0o600)
    os.replace(temporary, path)


def ensure_application_secret(
    api: ManagementAPI,
    desired: DesiredApp,
    application: dict[str, Any],
    secrets_file: Path,
    secrets: dict[str, Any],
    changes: list[str],
) -> None:
    if desired.type not in ("Traditional", "MachineToMachine"):
        return
    listed = api.list_application_secrets(application["id"])
    current = _find(listed, "name", APP_SECRET_NAME)
    if current is None:
        current = api.create_application_secret(application["id"], APP_SECRET_NAME)
        changes.append(f"create application secret {APP_SECRET_NAME} for {desired.name}")
    # v1.46 also creates a "Default secret" row for confidential apps. It is
    # intentionally left untouched for adopted applications; remove it manually
    # after confirming no other integration uses it.
    value = current.get("value") if isinstance(current, dict) else None
    if not isinstance(value, str) or not value:
        raise ProvisionError(
            f"Logto did not return secret {APP_SECRET_NAME!r} for {desired.name}; "
            "rotate it in the Admin Console and rerun"
        )

    record = {
        "app_id": application["id"],
        "client_id": application["id"],
        "client_secret": value,
        "secret_name": APP_SECRET_NAME,
    }
    previous = secrets["apps"].get(desired.key)
    if previous != record:
        secrets["apps"][desired.key] = record
        _write_secrets_file(secrets_file, secrets)
        changes.append(f"write secret record for {desired.key} to {secrets_file}")


def reconcile(
    api: ManagementAPI,
    state: DesiredState,
    management_indicator: str,
    secrets_file: Path | None,
    changes: list[str] | None = None,
) -> list[str]:
    changes = changes if changes is not None else []
    resources = api.list_resources()
    # Logto OSS has a default tenant for applications and an admin tenant for
    # the Console. Provisioning the admin tenant would create unusable apps.
    # Every management record carries tenantId; refuse anything but default.
    tenant_ids = {
        resource.get("tenantId") for resource in resources
        if isinstance(resource.get("tenantId"), str)
    }
    if tenant_ids != {DEFAULT_TENANT_ID}:
        raise ProvisionError(
            "Management API is not serving the Logto default tenant "
            f"(observed tenant IDs: {sorted(tenant_ids) or ['missing']}). "
            "Use the internal Core port 3001, not the Admin Console port 3002."
        )
    _, public_scopes = ensure_resource(
        api,
        "Agent CloudDrive Drive API",
        state.public_indicator,
        state.token_ttl,
        {name: DRIVE_SCOPE_DESCRIPTIONS.get(name, "Drive permission " + name) for name in state.drive_scopes},
        changes,
    )
    _, internal_scopes = ensure_resource(
        api,
        "Agent CloudDrive Internal Worker API",
        state.internal_audience,
        state.token_ttl,
        dict(INTERNAL_SCOPE_DESCRIPTIONS),
        changes,
    )

    applications = api.list_applications()
    app_records: dict[str, dict[str, Any]] = {}
    for desired in state.apps:
        app_records[desired.key] = ensure_application(api, desired, applications, changes)

    organization_scopes = api.list_organization_scopes()
    org_scope_records = {
        name: ensure_organization_scope(
            api, organization_scopes, name, ORG_SCOPE_DESCRIPTIONS[name], changes
        )
        for name in state.org_scopes
    }
    org_scope_ids = {name: record["id"] for name, record in org_scope_records.items()}
    resource_scope_ids = {name: record["id"] for name, record in public_scopes.items()}

    organization_roles = api.list_organization_roles()
    for desired in state.roles:
        ensure_organization_role(
            api, desired, organization_roles, org_scope_ids, resource_scope_ids, changes
        )

    ensure_management_role(
        api, resources, management_indicator, app_records["provisioner"], changes
    )
    ensure_consent_scopes(api, state, app_records["agent_oauth"], resource_scope_ids, changes)

    if secrets_file is not None:
        secrets = _read_secrets_file(secrets_file)
        for desired in state.apps:
            ensure_application_secret(
                api, desired, app_records[desired.key], secrets_file, secrets, changes
            )
    return changes


def planned_operations(state: DesiredState, secrets_file: Path) -> list[str]:
    operations = [
        f"ensure API resource {state.public_indicator} with scopes: {', '.join(state.drive_scopes)}",
        f"ensure API resource {state.internal_audience} with scopes: {', '.join(state.internal_scopes)}",
    ]
    for app in state.apps:
        detail = f"ensure application {app.name} ({app.type}) via marker {app.key}"
        if app.redirect_uris:
            detail += f", redirects: {', '.join(app.redirect_uris)}"
        if app.is_third_party:
            detail += ", third-party consent enabled"
        operations.append(detail)
    operations.append(f"ensure app secret {APP_SECRET_NAME!r} per confidential app; values never printed")
    operations.append(f"write client IDs and secrets to {secrets_file} with mode 0600")
    for scope, description in ORG_SCOPE_DESCRIPTIONS.items():
        operations.append(f"ensure organization scope {scope}: {description}")
    for role in state.roles:
        operations.append(
            f"ensure organization role {role.name} ({role.type}) with organization scopes "
            f"[{', '.join(role.org_scopes) or 'none'}] and API scopes "
            f"[{', '.join(role.resource_scopes)}]"
        )
    operations.append(
        f"ensure global M2M role {MANAGEMENT_ROLE_NAME!r} and assign it to the provisioner app"
    )
    operations.append(
        "ensure third-party Agent consent for API scopes "
        f"[{', '.join(state.agent_consent_resource_scopes)}] and user scopes "
        f"[{', '.join(state.agent_consent_user_scopes)}]"
    )
    return operations


def _validate_public_url(value: str) -> str:
    parsed = urllib.parse.urlsplit(value.strip())
    if parsed.scheme != "https" or not parsed.hostname:
        raise ProvisionError("public URL must be an absolute https origin")
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment or parsed.username or parsed.password:
        raise ProvisionError("public URL must be an origin without path, query or credentials")
    try:
        port = parsed.port
    except ValueError:
        raise ProvisionError("public URL contains an invalid port") from None
    if port not in (None, 443):
        raise ProvisionError("public URL must not contain a non-443 port")
    host = parsed.hostname.lower()
    if not HOST_PATTERN.fullmatch(host):
        raise ProvisionError("public URL hostname contains unsupported characters")
    return "https://" + host


def _validate_origin(value: str, label: str) -> str:
    parsed = urllib.parse.urlsplit(value.strip())
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ProvisionError(f"{label} must be an absolute http(s) origin")
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment or parsed.username or parsed.password:
        raise ProvisionError(f"{label} must be an origin without path, query or credentials")
    if not HOST_PATTERN.fullmatch(parsed.hostname.lower()):
        raise ProvisionError(f"{label} hostname contains unsupported characters")
    return value.rstrip("/")


def _validate_redirect(value: str) -> str:
    parsed = urllib.parse.urlsplit(value)
    if parsed.scheme not in ("https", "http") or not parsed.hostname:
        raise ProvisionError("Agent redirect URI must be an absolute http(s) URI")
    if any(character.isspace() or ord(character) < 32 for character in value):
        raise ProvisionError("Agent redirect URI contains control characters")
    if parsed.scheme == "http" and parsed.hostname not in ("localhost", "127.0.0.1", "::1"):
        raise ProvisionError("Agent redirect URI may use http only for loopback development")
    return value


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--dry-run", action="store_true",
                        help="print planned operations without credentials or network access")
    parser.add_argument("--public-url", default=os.environ.get("DRIVE_PUBLIC_URL", DEFAULT_PUBLIC_URL))
    parser.add_argument("--realm-file", type=Path, default=DEFAULT_REALM,
                        help="Keycloak realm template used to derive drive.* scopes")
    parser.add_argument("--agent-redirect-uri", default=os.environ.get("DRIVE_AGENT_REDIRECT_URI"))
    parser.add_argument("--internal-audience",
                        default=os.environ.get("DRIVE_INTERNAL_AUDIENCE", DEFAULT_INTERNAL_AUDIENCE))
    parser.add_argument("--drive-token-ttl", type=int,
                        default=int(os.environ.get("DRIVE_API_TOKEN_TTL", "300")))
    parser.add_argument("--management-url",
                        default=os.environ.get("LOGTO_MANAGEMENT_URL", "http://127.0.0.1:3001"),
                        help="internal Logto Core origin used for /api and /oidc/token")
    parser.add_argument("--management-resource",
                        default=os.environ.get("LOGTO_MANAGEMENT_RESOURCE", DEFAULT_MANAGEMENT_RESOURCE))
    parser.add_argument("--secrets-file", type=Path,
                        default=HERE / "secrets" / "logto-app-secrets.json")
    parser.add_argument("--bootstrap-client-id", default=os.environ.get("LOGTO_MANAGEMENT_CLIENT_ID"))
    parser.add_argument("--bootstrap-client-secret", default=os.environ.get("LOGTO_MANAGEMENT_CLIENT_SECRET"))
    parser.add_argument("--bootstrap-client-secret-file",
                        default=os.environ.get("LOGTO_MANAGEMENT_CLIENT_SECRET_FILE"))
    parser.add_argument("--bootstrap-credentials-file",
                        default=os.environ.get("LOGTO_MANAGEMENT_CREDENTIALS_FILE"))
    parser.add_argument("--management-token", default=os.environ.get("LOGTO_MANAGEMENT_TOKEN"))
    parser.add_argument("--management-token-file",
                        default=os.environ.get("LOGTO_MANAGEMENT_TOKEN_FILE"))
    parser.add_argument("--ca-file", type=Path,
                        help="CA bundle for an internal HTTPS Logto endpoint")
    parser.add_argument("--timeout", type=float, default=30)
    return parser.parse_args(argv)


def main(argv: Sequence[str] | None = None) -> int:
    load_dotenv()
    args = parse_args(argv)
    try:
        public_url = _validate_public_url(args.public_url)
        management_url = _validate_origin(args.management_url, "Management API URL")
        if management_url == public_url:
            raise ProvisionError(
                "Management API URL must be the internal Logto Core origin; the public gateway "
                "intentionally returns 404 for /api"
            )
        if not args.management_resource.strip():
            raise ProvisionError("Management API resource indicator must not be empty")
        if not args.internal_audience.strip() or any(c.isspace() for c in args.internal_audience):
            raise ProvisionError("internal audience must be a non-empty URI without whitespace")
        if not 30 <= args.drive_token_ttl <= 3600:
            raise ProvisionError("drive token TTL must be between 30 and 3600 seconds")
        drive_scopes = load_drive_scopes(args.realm_file)
        agent_redirect = _validate_redirect(
            args.agent_redirect_uri or public_url + "/drive/agent/callback"
        )
        state = build_desired_state(
            public_url,
            drive_scopes,
            internal_audience=args.internal_audience,
            agent_redirect_uri=agent_redirect,
            token_ttl=args.drive_token_ttl,
        )

        if args.dry_run:
            print("PLAN (offline; no Logto calls, no credentials read)")
            for operation in planned_operations(state, args.secrets_file):
                print("  - " + operation)
            return 0

        auth_kind, credential = resolve_management_auth(args)
        issuer = fetch_issuer(management_url, timeout=args.timeout, ca_file=args.ca_file)
        expected_issuer = public_url + "/oidc"
        if issuer != expected_issuer:
            raise ProvisionError(
                f"Logto discovery issuer {issuer!r} does not match {expected_issuer!r}; "
                "check ENDPOINT/ADMIN_ENDPOINT and the gateway Host/X-Forwarded-Proto configuration"
            )
        if auth_kind == "token":
            token = credential
        else:
            client_id, client_secret = credential
            token = fetch_management_token(
                management_url,
                client_id,
                client_secret,
                args.management_resource,
                timeout=args.timeout,
                ca_file=args.ca_file,
            )
        api = ManagementAPI(management_url, token, timeout=args.timeout, ca_file=args.ca_file)
        changes = reconcile(api, state, args.management_resource, args.secrets_file)
        if changes:
            for change in changes:
                print("changed: " + change)
        else:
            print("No changes: Logto configuration already matches the desired state.")
        return 0
    except ProvisionError as error:
        print("provisioning failed: " + str(error), file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
