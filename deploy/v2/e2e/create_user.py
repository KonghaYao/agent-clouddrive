#!/usr/bin/env python3
"""Create or reuse a dedicated Logto test user for the local browser e2e.

Credentials are written to a 0600 JSON file and never printed. The script is
idempotent: an existing user with the same e-mail is reused and its password is
reset to the value in the private file.
"""
from __future__ import annotations

import argparse
import base64
import json
import os
from pathlib import Path
import secrets
import ssl
import stat
import sys
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_EMAIL = "clouddrive-e2e@example.invalid"


def read_private(path: Path) -> str:
    mode = path.stat().st_mode
    if mode & (stat.S_IRWXG | stat.S_IRWXO):
        raise SystemExit(f"{path} must be mode 0600")
    return path.read_text().strip()


def request_json(base: str, method: str, path: str, token: str | None, body=None, ca: str | None = None) -> tuple[int, object]:
    data = None
    headers = {"Accept": "application/json"}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(base.rstrip("/") + path, data=data, headers=headers, method=method)
    context = ssl.create_default_context(cafile=ca) if ca else None
    try:
        with urllib.request.urlopen(req, timeout=30, context=context) as response:
            payload = response.read()
            return response.status, json.loads(payload) if payload else None
    except urllib.error.HTTPError as error:
        payload = error.read()
        try:
            detail = json.loads(payload) if payload else None
        except ValueError:
            detail = None
        return error.code, detail


def management_token(base: str, client_id: str, client_secret: str, resource: str, ca: str | None) -> str:
    form = urllib.parse.urlencode({"grant_type": "client_credentials", "resource": resource, "scope": "all"}).encode()
    basic = base64.b64encode(f"{client_id}:{client_secret}".encode()).decode()
    req = urllib.request.Request(base.rstrip("/") + "/oidc/token", data=form, headers={
        "Accept": "application/json", "Content-Type": "application/x-www-form-urlencoded",
        "Authorization": "Basic " + basic,
    }, method="POST")
    context = ssl.create_default_context(cafile=ca) if ca else None
    with urllib.request.urlopen(req, timeout=30, context=context) as response:
        data = json.loads(response.read())
    token = data.get("access_token") if isinstance(data, dict) else None
    if not isinstance(token, str) or not token:
        raise SystemExit("management token response did not contain access_token")
    return token


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--management-url", default=os.environ.get("LOGTO_MANAGEMENT_URL", "http://127.0.0.1:3001"))
    parser.add_argument("--management-resource", default=os.environ.get("LOGTO_MANAGEMENT_RESOURCE", "https://default.logto.app/api"))
    parser.add_argument("--credentials-file", type=Path,
                        default=Path(os.environ.get("LOGTO_MANAGEMENT_CREDENTIALS_FILE", "")))
    parser.add_argument("--email", default=os.environ.get("DRIVE_E2E_USER_EMAIL", DEFAULT_EMAIL))
    parser.add_argument("--output", type=Path, default=Path("/tmp/drive-e2e/user.json"))
    parser.add_argument("--ca-file", type=Path)
    args = parser.parse_args()

    if not args.credentials_file or not args.credentials_file.is_file():
        raise SystemExit("LOGTO_MANAGEMENT_CREDENTIALS_FILE is required")
    credentials = json.loads(read_private(args.credentials_file))
    if isinstance(credentials.get("apps"), dict):
        credentials = credentials["apps"].get("provisioner", {})
    client_id = credentials.get("client_id")
    client_secret = credentials.get("client_secret")
    if not client_id or not client_secret:
        raise SystemExit("management credentials file must contain client_id and client_secret")

    password = os.environ.get("DRIVE_E2E_USER_PASSWORD")
    username = os.environ.get("DRIVE_E2E_USERNAME")
    if args.output.exists():
        try:
            existing = json.loads(read_private(args.output))
            password = password or existing.get("password")
            username = username or existing.get("username")
        except (ValueError, OSError):
            pass
    password = password or secrets.token_urlsafe(24)
    username = username or ("cdrive_" + secrets.token_hex(6))

    ca = str(args.ca_file) if args.ca_file else None
    token = management_token(args.management_url, client_id, client_secret, args.management_resource, ca)
    status, users = request_json(args.management_url, "GET", "/api/users?page=1&page_size=20&search=" + urllib.parse.quote(args.email), token, ca=ca)
    if status != 200 or not isinstance(users, list):
        raise SystemExit(f"user search failed with HTTP {status}")
    matches = [user for user in users if isinstance(user, dict) and str(user.get("primaryEmail", "")).lower() == args.email.lower()]
    if len(matches) > 1:
        raise SystemExit("multiple test users match the configured e-mail")
    if matches:
        user_id = matches[0]["id"]
        if matches[0].get("username"):
            username = matches[0]["username"]
        else:
            status, _ = request_json(args.management_url, "PATCH", f"/api/users/{urllib.parse.quote(user_id)}", token, {"username": username}, ca=ca)
            if status not in (200, 204):
                raise SystemExit(f"username update failed with HTTP {status}")
        status, _ = request_json(args.management_url, "PATCH", f"/api/users/{urllib.parse.quote(user_id)}/password", token, {"password": password}, ca=ca)
        if status not in (200, 204):
            raise SystemExit(f"password reset failed with HTTP {status}")
    else:
        status, created = request_json(args.management_url, "POST", "/api/users", token, {
            "primaryEmail": args.email, "username": username, "password": password, "name": "CloudDrive E2E",
        }, ca=ca)
        if status not in (200, 201) or not isinstance(created, dict) or not created.get("id"):
            raise SystemExit(f"user creation failed with HTTP {status}")
        user_id = created["id"]

    args.output.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    args.output.parent.chmod(0o700)
    temporary = args.output.with_name(args.output.name + ".tmp")
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(descriptor, "w") as handle:
        json.dump({"email": args.email, "username": username, "password": password, "user_id": user_id}, handle)
    temporary.chmod(0o600)
    os.replace(temporary, args.output)
    print(json.dumps({"created": not matches, "user_id": user_id, "credentials_file": str(args.output)}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
