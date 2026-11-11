import re
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
CONFIG = HERE.parent / "gateway" / "nginx.conf"


def location_headers(text: str) -> set[str]:
    headers = set()
    for match in re.finditer(r"^\s*location\s+((?:=|\^~)?\s*[^\s{]+)\s*\{", text, re.MULTILINE):
        headers.add(re.sub(r"\s+", " ", match.group(1)).strip())
    return headers


def location_block(text: str, header: str) -> str:
    marker = "location " + header + " {"
    start = text.index(marker)
    index = text.index("{", start)
    depth = 0
    for position in range(index, len(text)):
        if text[position] == "{":
            depth += 1
        elif text[position] == "}":
            depth -= 1
            if depth == 0:
                return text[start:position + 1]
    raise AssertionError(f"unterminated location {header}")


class RouteTable:
    """Evaluate nginx exact/exact-prefix/fallback precedence for our config."""

    def __init__(self, text: str):
        self.exact = {}
        self.prefix = {}
        self.fallback = None
        for match in re.finditer(
            r"^\s*location\s+(=\s+[^\s{]+|\^~\s+[^\s{]+|[^\s{]+)\s*\{",
            text,
            re.MULTILINE,
        ):
            header = re.sub(r"\s+", " ", match.group(1)).strip()
            block = location_block(text, header)
            if header.startswith("= "):
                self.exact[header[2:]] = block
            elif header.startswith("^~ "):
                self.prefix[header[3:]] = block
            elif header == "/":
                self.fallback = block
            else:
                # Plain prefix locations (none are used for public targets).
                self.prefix[header] = block

    def match(self, path: str) -> str:
        if path in self.exact:
            return self.exact[path]
        candidates = [prefix for prefix in self.prefix if path.startswith(prefix)]
        if candidates:
            return self.prefix[max(candidates, key=len)]
        assert self.fallback is not None
        return self.fallback


def target(block: str) -> str:
    proxy = re.search(r"proxy_pass\s+(\$[a-z_]+);", block)
    if proxy:
        return proxy.group(1)
    redirect = re.search(r"return\s+(\d{3})", block)
    if redirect:
        return "return " + redirect.group(1)
    raise AssertionError("no proxy_pass or return in block")


class GatewayWhitelistTests(unittest.TestCase):
    def setUp(self):
        self.text = CONFIG.read_text()
        self.routes = RouteTable(self.text)

    def test_expected_locations_are_present(self):
        headers = location_headers(self.text)
        expected = {
            "= /",
            "= /drive",
            "= /drive/auth",
            "^~ /drive/auth/",
            "= /drive/bff",
            "^~ /drive/bff/",
            "^~ /drive/",
            "= /v2",
            "^~ /v2/",
            "^~ /s/",
            "= /oidc",
            "^~ /oidc/",
            "= /sign-in",
            "^~ /sign-in/",
            "= /register",
            "^~ /register/",
            "= /forgot-password",
            "^~ /forgot-password/",
            "= /consent",
            "^~ /consent/",
            "^~ /assets/",
            "= /api/experience",
            "^~ /api/experience/",
            "= /api/.well-known/sign-in-exp",
            "= /api/.well-known/phrases",
            "= /api/interaction/consent",
            "^~ /console",
            "^~ /api/",
            "^~ /internal/",
            "^~ /jobs/",
            "/",
        }
        self.assertEqual(headers, expected)

    def test_public_targets(self):
        self.assertEqual(target(self.routes.match("/")), "return 302")
        self.assertIn("proxy_pass $drive_web_upstream;", self.routes.match("/drive/"))
        self.assertIn("proxy_pass $drive_web_upstream;", self.routes.match("/drive/"))
        self.assertIn("proxy_pass $drive_web_upstream;", self.routes.match("/drive/files"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/drive/auth/login"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/drive/auth/callback"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/drive/bff/session"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/drive/bff/v1/files"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/v2"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/v2/files"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/s/share-token"))
        self.assertIn("proxy_pass $drive_api_upstream;", self.routes.match("/s/share-token/pages/1"))
        for path in (
            "/oidc",
            "/oidc/.well-known/openid-configuration",
            "/sign-in",
            "/sign-in/password",
            "/register",
            "/register/foo",
            "/forgot-password",
            "/forgot-password/sent",
            "/consent",
            "/consent/foo",
            "/assets/app.css",
            "/api/experience",
            "/api/experience/settings",
            "/api/.well-known/sign-in-exp",
            "/api/.well-known/phrases",
            "/api/interaction/consent",
        ):
            with self.subTest(path=path):
                self.assertIn("proxy_pass $logto_core_upstream;", self.routes.match(path))

    def test_admin_and_management_paths_are_404(self):
        for path in (
            "/console",
            "/console/",
            "/console/applications",
            "/api/users",
            "/api/applications",
            "/api/resources",
            "/api/organization-roles",
            "/api/organization-scopes",
            "/api/roles",
            "/api/interaction/consent/extra",
            "/api/experience-extra",
            "/drive/auth",
            "/drive/bff",
            "/internal/jobs",
            "/internal/jobs/claim",
            "/jobs",
            "/jobs/1",
            "/unknown",
        ):
            with self.subTest(path=path):
                block = self.routes.match(path)
                self.assertIn("return 404", block)
                self.assertNotIn("proxy_pass", block)
                self.assertNotIn("3002", block)

    def test_method_restrictions_on_read_only_logto_endpoints(self):
        for header in ("= /api/.well-known/sign-in-exp", "= /api/.well-known/phrases"):
            block = location_block(self.text, header)
            self.assertIn("if ($request_method != GET)", block)
        consent = location_block(self.text, "= /api/interaction/consent")
        self.assertIn("if ($request_method !~ ^(GET|POST)$)", consent)

    def test_forwarded_headers_are_fixed(self):
        self.assertIn("map $host $clouddrive_public_host", self.text)
        self.assertIn("X-Forwarded-Proto https", self.text)
        self.assertIn("proxy_set_header Host $clouddrive_public_host;", self.text)
        self.assertIn("proxy_set_header Forwarded \"\";", self.text)
        self.assertNotIn("X-Forwarded-Proto $scheme", self.text)
        self.assertNotIn("proxy_set_header Host $http_host", self.text)

    def test_no_admin_upstream_or_public_api_proxy(self):
        self.assertNotIn("logto:3002", self.text)
        self.assertNotIn("localhost:3002", self.text)
        self.assertNotIn("127.0.0.1:3002", self.text)
        self.assertIn("resolver 127.0.0.11", self.text)
        api_fallback = location_block(self.text, "^~ /api/")
        self.assertIn("return 404", api_fallback)
        self.assertNotIn("proxy_pass", api_fallback)
        console = location_block(self.text, "^~ /console")
        self.assertIn("return 404", console)
        self.assertNotIn("proxy_pass", console)

    def test_http_listener_redirects_only_public_host(self):
        http_server = self.text[self.text.index("listen 80 default_server"):]
        self.assertIn("if ($clouddrive_public_host = \"\")", http_server)
        self.assertIn("return 404", http_server)
        self.assertIn("return 308 https://$clouddrive_public_host$request_uri;", http_server)


if __name__ == "__main__":
    unittest.main(verbosity=2)
