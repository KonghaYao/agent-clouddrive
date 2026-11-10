#!/usr/bin/env python3
"""Prepare deploy/v2 local configuration without deploying anything.

Creates:
- .env from .env.example (preserving operator-edited lines on rerun)
- secrets/postgres_password, secrets/logto_db_password (random, 0600)
- secrets/logto_db_url, secrets/clouddrive_db_url (0600)
- secrets/v2_s3_access_key, secrets/v2_s3_secret_key,
  secrets/v2_meili_master_key, secrets/v2_nats_token (0600)
- secrets/tls_certificate, secrets/tls_private_key (copied or self-signed)
- generated/nginx.conf rendered from gateway/nginx.conf

No secret value is printed. The TLS private key and password files are 0600
on the host; Docker Compose mounts file secrets read-only into containers.
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import sys
import urllib.parse

HERE = Path(__file__).resolve().parent
TEMPLATE = HERE / "gateway" / "nginx.conf"
MARKER_PREFIX = "# agent-clouddrive-v2 gateway template sha256: "
HOST_PATTERN = re.compile(r"^[a-z0-9](?:[a-z0-9._-]{0,251}[a-z0-9])?$")


def validate_hostname(host: str, label: str) -> str:
    host = host.lower()
    if not HOST_PATTERN.fullmatch(host):
        raise ValueError(f"{label} hostname contains unsupported characters")
    return host


def parse_public_url(value: str) -> tuple[str, str]:
    parsed = urllib.parse.urlsplit(value.strip())
    if parsed.scheme != "https":
        raise ValueError("public URL must use https")
    if not parsed.hostname:
        raise ValueError("public URL must include a hostname")
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment:
        raise ValueError("public URL must be an origin without path, query or fragment")
    if parsed.username or parsed.password:
        raise ValueError("public URL must not contain credentials")
    if parsed.port not in (None, 443):
        raise ValueError("public URL must not contain a non-443 port")
    host = validate_hostname(parsed.hostname, "public URL")
    if not host:
        raise ValueError("public URL hostname is invalid")
    return "https://" + host, host


def parse_upstream(value: str, label: str) -> str:
    parsed = urllib.parse.urlsplit(value.strip())
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError(f"{label} must be an http(s) origin")
    if parsed.path not in ("", "/") or parsed.query or parsed.fragment or parsed.username:
        raise ValueError(f"{label} must be an origin without path, query or credentials")
    validate_hostname(parsed.hostname, label)
    return value.rstrip("/")


def write_if_changed(path: Path, content: str, mode: int) -> bool:
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists() and path.read_text() == content:
        path.chmod(mode)
        return False
    temporary = path.with_name(path.name + ".tmp")
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, mode)
    with os.fdopen(descriptor, "w") as handle:
        handle.write(content)
    temporary.chmod(mode)
    os.replace(temporary, path)
    return True


def copy_private(source: Path, destination: Path) -> None:
    destination.parent.mkdir(parents=True, exist_ok=True)
    temporary = destination.with_name(destination.name + ".tmp")
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(descriptor, "wb") as handle:
        handle.write(source.read_bytes())
    temporary.chmod(0o600)
    os.replace(temporary, destination)


def ensure_random(path: Path, length: int = 48) -> str:
    if path.exists():
        value = path.read_text().strip()
        if value:
            path.chmod(0o600)
            return value
    value = secrets.token_urlsafe(length)
    write_if_changed(path, value + "\n", 0o600)
    return value


def ensure_session_key(path: Path) -> None:
    """Create the 32-byte BFF AES key as base64 text (0600)."""
    if path.exists():
        path.chmod(0o600)
        return
    value = base64.urlsafe_b64encode(secrets.token_bytes(32)).decode("ascii")
    write_if_changed(path, value + "\n", 0o600)


def database_url(user: str, password: str, database: str, host: str) -> str:
    quoted = urllib.parse.quote(password, safe="")
    return f"postgres://{user}:{quoted}@{host}:5432/{database}?sslmode=disable\n"


def generate_self_signed(certificate: Path, private_key: Path, host: str) -> None:
    openssl = shutil.which("openssl")
    if not openssl:
        raise SystemExit("--self-signed requires openssl on PATH")
    certificate.parent.mkdir(parents=True, exist_ok=True)
    result = subprocess.run(
        [
            openssl, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(private_key), "-out", str(certificate),
            "-days", "825", "-subj", f"/CN={host}",
            "-addext", f"subjectAltName=DNS:{host}",
        ],
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        raise SystemExit("openssl failed to create a self-signed certificate: " + result.stderr.strip())
    private_key.chmod(0o600)
    certificate.chmod(0o644)


def update_env(env_path: Path, replacements: dict[str, str]) -> None:
    source = HERE / ".env.example"
    lines = env_path.read_text().splitlines() if env_path.exists() else source.read_text().splitlines()
    seen: set[str] = set()
    output: list[str] = []
    for line in lines:
        key = line.split("=", 1)[0] if "=" in line and not line.lstrip().startswith("#") else ""
        if key in replacements:
            output.append(key + "=" + replacements[key])
            seen.add(key)
        else:
            output.append(line)
    missing = [key for key in replacements if key not in seen]
    if missing and output and output[-1].strip():
        output.append("")
    output.extend(key + "=" + replacements[key] for key in missing)
    write_if_changed(env_path, "\n".join(output).rstrip("\n") + "\n", 0o600)


def render_gateway(public_host: str, web: str, api: str, logto: str) -> str:
    template = TEMPLATE.read_text()
    values = {
        "__PUBLIC_HOST__": public_host,
        "__DRIVE_WEB_UPSTREAM__": web,
        "__DRIVE_API_UPSTREAM__": api,
        "__LOGTO_CORE_UPSTREAM__": logto,
    }
    for placeholder, value in values.items():
        if placeholder not in template:
            raise SystemExit(f"gateway template is missing {placeholder}")
        template = template.replace(placeholder, value)
    marker = MARKER_PREFIX + hashlib.sha256(TEMPLATE.read_bytes()).hexdigest()
    return marker + "\n" + template


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--public-url", default="https://drive.example.com")
    parser.add_argument("--directory", type=Path, default=HERE)
    parser.add_argument("--tls-cert", type=Path)
    parser.add_argument("--tls-key", type=Path)
    parser.add_argument("--self-signed", action="store_true",
                        help="create a self-signed certificate for local preview only")
    parser.add_argument("--gateway-bind-address", default="0.0.0.0")
    parser.add_argument("--gateway-http-port", type=int, default=80)
    parser.add_argument("--gateway-https-port", type=int, default=443)
    parser.add_argument("--logto-bind-address", default="127.0.0.1")
    parser.add_argument("--logto-core-port", type=int, default=3001)
    parser.add_argument("--logto-admin-port", type=int, default=3002)
    parser.add_argument("--logto-admin-endpoint", default="http://localhost:3002")
    parser.add_argument("--web-upstream", default="http://clouddrive-web:8080")
    parser.add_argument("--api-upstream", default="http://clouddrive-api:8080")
    parser.add_argument("--logto-upstream", default="http://logto:3001")
    parser.add_argument("--management-url", default="http://127.0.0.1:3001")
    parser.add_argument("--management-resource", default="https://default.logto.app/api")
    parser.add_argument("--agent-redirect-uri")
    parser.add_argument("--internal-audience", default="urn:agent-clouddrive:internal:worker")
    parser.add_argument("--drive-token-ttl", type=int, default=300)
    parser.add_argument("--db-host", default="postgres")
    parser.add_argument("--check", action="store_true",
                        help="verify generated/nginx.conf was rendered from the current template")
    args = parser.parse_args()

    target = args.directory.resolve()
    generated = target / "generated"
    marker = MARKER_PREFIX + hashlib.sha256(TEMPLATE.read_bytes()).hexdigest()
    if args.check:
        rendered = generated / "nginx.conf"
        if not rendered.exists():
            print("generated/nginx.conf is missing; run setup.py first", file=sys.stderr)
            return 1
        first = rendered.read_text().splitlines()[0] if rendered.read_text().strip() else ""
        if first != marker:
            print("generated/nginx.conf was rendered from an older gateway template", file=sys.stderr)
            return 1
        print("generated/nginx.conf is current")
        return 0

    try:
        public_url, public_host = parse_public_url(args.public_url)
        web = parse_upstream(args.web_upstream, "web upstream")
        api = parse_upstream(args.api_upstream, "api upstream")
        logto = parse_upstream(args.logto_upstream, "Logto upstream")
        management_url = parse_upstream(args.management_url, "Management API URL")
        admin_endpoint = parse_upstream(args.logto_admin_endpoint, "ADMIN_ENDPOINT")
    except ValueError as error:
        parser.error(str(error))

    for name, port in (
        ("gateway-http-port", args.gateway_http_port),
        ("gateway-https-port", args.gateway_https_port),
        ("logto-core-port", args.logto_core_port),
        ("logto-admin-port", args.logto_admin_port),
    ):
        if not 1 <= port <= 65535:
            parser.error(f"{name} must be between 1 and 65535")
    if not 30 <= args.drive_token_ttl <= 3600:
        parser.error("drive-token-ttl must be between 30 and 3600 seconds")

    agent_redirect = args.agent_redirect_uri or public_url + "/drive/agent/callback"
    redirect = urllib.parse.urlsplit(agent_redirect)
    if redirect.scheme not in ("https", "http") or not redirect.hostname:
        parser.error("agent redirect URI must be an absolute http(s) URI")
    if redirect.scheme == "http" and redirect.hostname not in ("localhost", "127.0.0.1", "::1"):
        parser.error("agent redirect URI may use http only for loopback development")

    target.mkdir(parents=True, exist_ok=True)
    secret_dir = target / "secrets"
    secret_dir.mkdir(mode=0o700, exist_ok=True)
    secret_dir.chmod(0o700)
    generated.mkdir(mode=0o700, exist_ok=True)
    generated.chmod(0o700)

    postgres_password = ensure_random(secret_dir / "postgres_password")
    logto_password = ensure_random(secret_dir / "logto_db_password")
    write_if_changed(
        secret_dir / "logto_db_url",
        database_url("logto", logto_password, "logto", args.db_host),
        0o600,
    )
    write_if_changed(
        secret_dir / "clouddrive_db_url",
        database_url("clouddrive", postgres_password, "clouddrive", args.db_host),
        0o600,
    )

    # CloudDrive 2.0 data-plane credentials. These are distinct from v1
    # (s3_access_key/meili_master_key/nats_token) and are never placed in .env.
    for name in ("v2_s3_access_key", "v2_s3_secret_key", "v2_meili_master_key", "v2_nats_token"):
        ensure_random(secret_dir / name, 32)
    ensure_session_key(secret_dir / "bff_session_key")

    certificate = secret_dir / "tls_certificate"
    private_key = secret_dir / "tls_private_key"
    if args.tls_cert or args.tls_key:
        if not args.tls_cert or not args.tls_key:
            parser.error("--tls-cert and --tls-key must be provided together")
        for source, destination in ((args.tls_cert, certificate), (args.tls_key, private_key)):
            if not source.is_file():
                parser.error(f"TLS file not found: {source}")
            copy_private(source, destination)
    elif args.self_signed and not (certificate.exists() and private_key.exists()):
        generate_self_signed(certificate, private_key, public_host)
    elif not (certificate.exists() and private_key.exists()):
        parser.error("HTTPS requires --tls-cert/--tls-key, or --self-signed for local preview")

    rendered = render_gateway(public_host, web, api, logto)
    write_if_changed(generated / "nginx.conf", rendered, 0o644)

    update_env(target / ".env", {
        "DRIVE_PUBLIC_URL": public_url,
        "DRIVE_PUBLIC_HOST": public_host,
        "GATEWAY_BIND_ADDRESS": args.gateway_bind_address,
        "GATEWAY_HTTP_PORT": str(args.gateway_http_port),
        "GATEWAY_HTTPS_PORT": str(args.gateway_https_port),
        "LOGTO_BIND_ADDRESS": args.logto_bind_address,
        "LOGTO_CORE_PORT": str(args.logto_core_port),
        "LOGTO_ADMIN_PORT": str(args.logto_admin_port),
        "LOGTO_ADMIN_ENDPOINT": admin_endpoint,
        "LOGTO_CORE_UPSTREAM": logto,
        "DRIVE_WEB_UPSTREAM": web,
        "DRIVE_API_UPSTREAM": api,
        "DRIVE_AGENT_REDIRECT_URI": agent_redirect,
        "DRIVE_BFF_SESSION_KEY_FILE": str(secret_dir / "bff_session_key"),
        "LOGTO_MANAGEMENT_URL": management_url,
        "LOGTO_MANAGEMENT_RESOURCE": args.management_resource,
        "DRIVE_INTERNAL_AUDIENCE": args.internal_audience,
        "DRIVE_API_TOKEN_TTL": str(args.drive_token_ttl),
        "POSTGRES_DB": "clouddrive",
        "POSTGRES_USER": "clouddrive",
        "LOGTO_DB_NAME": "logto",
        "LOGTO_DB_USER": "logto",
        "DRIVE_V2_S3_ENDPOINT": "http://rustfs-v2:9000",
        "DRIVE_V2_S3_REGION": "us-east-1",
        "DRIVE_V2_S3_BUCKET": "drive-v2",
        "DRIVE_V2_S3_FORCE_PATH_STYLE": "true",
        "DRIVE_V2_MEILI_URL": "http://meilisearch-v2:7700",
        "DRIVE_V2_MEILI_INDEX": "drive-v2",
        "DRIVE_V2_NATS_URL": "nats://nats-v2:4222",
        "DRIVE_V2_NATS_STREAM": "DRIVE_V2",
        "DRIVE_V2_NATS_SUBJECT_PREFIX": "drive.v2",
    })

    print(f"Public URL: {public_url}")
    print(f"Wrote {target / '.env'} and {generated / 'nginx.conf'}")
    print(f"Secrets: {secret_dir} (values not shown)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
