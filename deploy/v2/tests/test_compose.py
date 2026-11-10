import os
from pathlib import Path
import shutil
import subprocess
import unittest

HERE = Path(__file__).resolve().parent
COMPOSE = HERE.parent / "compose.yaml"
ENV_EXAMPLE = HERE.parent / ".env.example"
INIT = HERE.parent / "postgres" / "init.sh"


class ComposeStaticTests(unittest.TestCase):
    def setUp(self):
        self.text = COMPOSE.read_text()

    def test_images_are_pinned(self):
        self.assertIn(
            "svhd/logto:1.46.0@sha256:d5e208ce705cbcf7c79ddba421216eb65413d0b0531aa658fb22a4ba659be983",
            self.text,
        )
        self.assertIn(
            "postgres:17.11-alpine@sha256:eee6c6e1b0894fa4fe0075eb054af9fd1cf39a35321c2d4110626cfe506411fb",
            self.text,
        )
        self.assertIn(
            "nginx:1.28.0-alpine@sha256:30f1c0d78e0ad60901648be663a710bdadf19e4c10ac6782c235200619158284",
            self.text,
        )
        self.assertIn(
            "rustfs/rustfs:1.0.3@sha256:9ca9559533b537d10482fe923288b676ad08f92a7069d9a17327fbae3cab688b",
            self.text,
        )
        self.assertIn(
            "getmeili/meilisearch:v1.55.0@sha256:ff546679970126f8822e15d1b6a06bfbff1f2ce2e43f810cfb5258012f92de5c",
            self.text,
        )
        self.assertIn(
            "nats:2.15.1-alpine@sha256:7ae34c25dfd6fe2e01c6483eabef20d796690fdcac6c4d94ca780a6cf9877fde",
            self.text,
        )

    def test_logto_ports_are_loopback_only(self):
        self.assertIn('${LOGTO_BIND_ADDRESS:-127.0.0.1}:${LOGTO_CORE_PORT:-3001}:3001', self.text)
        self.assertIn('${LOGTO_BIND_ADDRESS:-127.0.0.1}:${LOGTO_ADMIN_PORT:-3002}:3002', self.text)
        self.assertNotRegex(self.text, r'["\']3002:3002["\']')
        self.assertNotIn('"3002:3002"', self.text)

    def test_logto_configuration_preserves_public_issuer_and_trusted_proxy(self):
        self.assertIn("ENDPOINT: ${DRIVE_PUBLIC_URL:-https://drive.example.com}", self.text)
        self.assertIn("ADMIN_ENDPOINT: ${LOGTO_ADMIN_ENDPOINT:-http://localhost:3002}", self.text)
        self.assertIn('TRUST_PROXY_HEADER: "1"', self.text)
        self.assertIn("npm run cli db seed -- --swe", self.text)
        self.assertIn("/api/status", self.text)

    def test_database_accounts_are_separate_and_not_in_env(self):
        self.assertIn("POSTGRES_USER: ${POSTGRES_USER:-clouddrive}", self.text)
        self.assertIn("LOGTO_DB_USER: ${LOGTO_DB_USER:-logto}", self.text)
        init = INIT.read_text()
        self.assertIn("CREATE ROLE %I LOGIN PASSWORD %L", init)
        self.assertIn("CREATE DATABASE %I OWNER %I", init)
        self.assertIn("LOGTO_DB_USER", init)
        self.assertNotIn("password=", self.text.lower())
        self.assertNotIn("client_secret", self.text.lower())
        self.assertNotIn("postgres_password=", ENV_EXAMPLE.read_text())

    def test_gateway_uses_generated_config_and_never_mounts_admin(self):
        self.assertIn("./generated/nginx.conf:/etc/nginx/nginx.conf:ro", self.text)
        self.assertIn("tls_certificate", self.text)
        self.assertIn("tls_private_key", self.text)
        self.assertNotIn("logto:3002", self.text)
        self.assertNotIn(":3002:3002", self.text)

    def test_optional_compose_config_validation(self):
        if os.environ.get("RUN_DOCKER_COMPOSE_TESTS") != "1":
            self.skipTest("set RUN_DOCKER_COMPOSE_TESTS=1 to validate with Docker Compose")
        if shutil.which("docker") is None:
            self.skipTest("docker is unavailable")
        result = subprocess.run(
            ["docker", "compose", "-f", str(COMPOSE), "--env-file", str(ENV_EXAMPLE), "config", "--quiet"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
