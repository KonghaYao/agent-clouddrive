import copy
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent))

import provision  # noqa: E402


class FakeLogto:
    """In-memory implementation of the ManagementAPI methods used by reconcile."""

    def __init__(self, management_indicator=provision.DEFAULT_MANAGEMENT_RESOURCE):
        self.counter = 0
        self.resources = [{
            "tenantId": "default",
            "id": "management-api",
            "name": "Logto Management API",
            "indicator": management_indicator,
            "accessTokenTtl": 3600,
            "scopes": [{
                "id": "management-api-all",
                "resourceId": "management-api",
                "name": "all",
                "description": "Default scope for Management API",
            }],
        }]
        self.applications = []
        self.application_secrets = {}
        self.application_roles = {}
        self.roles = [{
            "id": "management-role",
            "name": provision.MANAGEMENT_ROLE_NAME,
            "description": "Seeded management API access role",
            "type": "MachineToMachine",
        }]
        self.role_scopes = {"management-role": ["management-api-all"]}
        self.organization_scopes = []
        self.organization_roles = []
        self.organization_role_scopes = {}
        self.organization_role_resource_scopes = {}
        self.consent = {}

    def _id(self, prefix):
        self.counter += 1
        return f"{prefix}-{self.counter}"

    # API resources -----------------------------------------------------
    def list_resources(self):
        return copy.deepcopy(self.resources)

    def create_resource(self, name, indicator, access_token_ttl):
        record = {"tenantId": "default", "id": self._id("resource"), "name": name,
                  "indicator": indicator, "accessTokenTtl": access_token_ttl, "scopes": []}
        self.resources.append(record)
        return copy.deepcopy(record)

    def _resource(self, resource_id):
        return next(record for record in self.resources if record["id"] == resource_id)

    def update_resource(self, resource_id, body):
        record = self._resource(resource_id)
        record.update(copy.deepcopy(body))
        return copy.deepcopy(record)

    def create_resource_scope(self, resource_id, name, description):
        resource = self._resource(resource_id)
        record = {"id": self._id("scope"), "resourceId": resource_id,
                  "name": name, "description": description}
        resource["scopes"].append(record)
        return copy.deepcopy(record)

    def update_resource_scope(self, resource_id, scope_id, description):
        resource = self._resource(resource_id)
        scope = next(item for item in resource["scopes"] if item["id"] == scope_id)
        scope["description"] = description
        return copy.deepcopy(scope)

    # Applications ------------------------------------------------------
    def list_applications(self):
        return copy.deepcopy(self.applications)

    def create_application(self, body):
        record = {
            "id": self._id("app"),
            "name": body["name"],
            "description": body.get("description"),
            "type": body["type"],
            "oidcClientMetadata": copy.deepcopy(body.get("oidcClientMetadata", {})),
            "customClientMetadata": copy.deepcopy(body.get("customClientMetadata", {})),
            "customData": copy.deepcopy(body.get("customData", {})),
            "isThirdParty": bool(body.get("isThirdParty", False)),
            "secret": "internal-secret-not-returned",
        }
        self.applications.append(record)
        return copy.deepcopy(record)

    def _application(self, application_id):
        return next(record for record in self.applications if record["id"] == application_id)

    def update_application(self, application_id, body):
        record = self._application(application_id)
        record.update(copy.deepcopy(body))
        return copy.deepcopy(record)

    def list_application_secrets(self, application_id):
        return copy.deepcopy(self.application_secrets.get(application_id, []))

    def create_application_secret(self, application_id, name):
        if any(item["name"] == name for item in self.application_secrets.get(application_id, [])):
            raise AssertionError("duplicate secret name created")
        record = {"name": name, "value": f"fake-secret-{application_id}-{name}"}
        self.application_secrets.setdefault(application_id, []).append(record)
        return copy.deepcopy(record)

    # Global roles ------------------------------------------------------
    def list_roles(self):
        return copy.deepcopy(self.roles)

    def create_role(self, body):
        record = {"id": self._id("role"), "name": body["name"],
                  "description": body.get("description"), "type": body.get("type", "User")}
        self.roles.append(record)
        self.role_scopes[record["id"]] = list(body.get("scopeIds", []))
        return copy.deepcopy(record)

    def _role(self, role_id):
        return next(record for record in self.roles if record["id"] == role_id)

    def list_role_scopes(self, role_id):
        return [{"id": scope_id} for scope_id in self.role_scopes.get(role_id, [])]

    def add_role_scopes(self, role_id, scope_ids):
        self.role_scopes.setdefault(role_id, []).extend(scope_ids)

    def list_application_roles(self, application_id):
        return [self._role(role_id) for role_id in self.application_roles.get(application_id, [])]

    def assign_application_roles(self, application_id, role_ids):
        self.application_roles.setdefault(application_id, []).extend(role_ids)

    # Organization template --------------------------------------------
    def list_organization_scopes(self):
        return copy.deepcopy(self.organization_scopes)

    def create_organization_scope(self, name, description):
        record = {"id": self._id("org-scope"), "name": name, "description": description}
        self.organization_scopes.append(record)
        return copy.deepcopy(record)

    def update_organization_scope(self, scope_id, description):
        record = next(item for item in self.organization_scopes if item["id"] == scope_id)
        record["description"] = description
        return copy.deepcopy(record)

    def list_organization_roles(self):
        return copy.deepcopy(self.organization_roles)

    def create_organization_role(self, body):
        record = {
            "id": self._id("org-role"),
            "name": body["name"],
            "description": body.get("description"),
            "type": body.get("type", "User"),
        }
        self.organization_roles.append(record)
        self.organization_role_scopes[record["id"]] = list(body.get("organizationScopeIds", []))
        self.organization_role_resource_scopes[record["id"]] = list(body.get("resourceScopeIds", []))
        return copy.deepcopy(record)

    def _organization_role(self, role_id):
        return next(record for record in self.organization_roles if record["id"] == role_id)

    def update_organization_role(self, role_id, body):
        record = self._organization_role(role_id)
        record.update(copy.deepcopy(body))
        return copy.deepcopy(record)

    def list_organization_role_scopes(self, role_id):
        return [{"id": scope_id} for scope_id in self.organization_role_scopes.get(role_id, [])]

    def replace_organization_role_scopes(self, role_id, scope_ids):
        self.organization_role_scopes[role_id] = list(scope_ids)

    def list_organization_role_resource_scopes(self, role_id):
        return [{"id": scope_id} for scope_id in self.organization_role_resource_scopes.get(role_id, [])]

    def replace_organization_role_resource_scopes(self, role_id, scope_ids):
        self.organization_role_resource_scopes[role_id] = list(scope_ids)

    # Third-party consent ----------------------------------------------
    def get_user_consent_scopes(self, application_id):
        data = self.consent.get(application_id, {"resource": set(), "user": set()})
        return {
            "organizationScopes": [],
            "resourceScopes": [],
            "organizationResourceScopes": [
                {"resource": {"id": "public", "name": "Drive API", "indicator": provision.DEFAULT_PUBLIC_URL + "/v2"},
                 "scopes": [{"id": scope_id} for scope_id in sorted(data["resource"])]}
            ] if data["resource"] else [],
            "userScopes": sorted(data["user"]),
        }

    def assign_user_consent_scopes(self, application_id, body):
        data = self.consent.setdefault(application_id, {"resource": set(), "user": set()})
        data["resource"].update(body.get("organizationResourceScopes", []))
        data["user"].update(body.get("userScopes", []))


class ProvisionTests(unittest.TestCase):
    def state(self):
        return provision.build_desired_state(
            "https://drive.example.com",
            provision.load_drive_scopes(provision.DEFAULT_REALM),
        )

    def test_drive_scopes_are_derived_from_keycloak_realm(self):
        scopes = provision.load_drive_scopes(provision.DEFAULT_REALM)
        self.assertEqual(
            scopes,
            (
                "drive.read",
                "drive.write",
                "drive.delete",
                "drive.restore",
                "drive.convert",
                "drive.share.request",
                "drive.feedback",
            ),
        )

    def test_desired_roles_cover_personal_and_team_drives(self):
        state = self.state()
        roles = {role.name: role for role in state.roles}
        self.assertEqual(set(roles), {"drive-owner", "drive-editor", "drive-viewer", "drive-agent"})
        self.assertEqual(roles["drive-owner"].org_scopes, state.org_scopes)
        self.assertEqual(roles["drive-owner"].resource_scopes, state.drive_scopes)
        self.assertEqual(roles["drive-agent"].type, "MachineToMachine")
        self.assertIn("drive.read", roles["drive-agent"].resource_scopes)
        self.assertNotIn("drive.write", roles["drive-agent"].resource_scopes)
        self.assertEqual(
            [app.key for app in state.apps],
            ["web", "agent_oauth", "agent_resident", "provisioner"],
        )
        self.assertTrue(next(app for app in state.apps if app.key == "agent_oauth").is_third_party)
        self.assertEqual(state.public_indicator, "https://drive.example.com/v2")
        self.assertEqual(state.internal_audience, "urn:agent-clouddrive:internal:worker")

    def test_reconcile_is_idempotent_and_keeps_one_secret_per_app(self):
        fake = FakeLogto()
        state = self.state()
        with tempfile.TemporaryDirectory() as directory:
            secrets_file = Path(directory) / "secrets" / "logto-app-secrets.json"
            before = provision.reconcile(
                fake, state, provision.DEFAULT_MANAGEMENT_RESOURCE, secrets_file
            )
            self.assertTrue(before)
            contents = secrets_file.read_text()
            self.assertEqual(secrets_file.stat().st_mode & 0o777, 0o600)
            self.assertEqual(secrets_file.parent.stat().st_mode & 0o777, 0o700)

            after = provision.reconcile(
                fake, state, provision.DEFAULT_MANAGEMENT_RESOURCE, secrets_file
            )
            self.assertEqual(after, [])
            self.assertEqual(secrets_file.read_text(), contents)

        self.assertEqual(len(fake.resources), 3)
        indicators = {resource["indicator"] for resource in fake.resources}
        self.assertIn(provision.DEFAULT_MANAGEMENT_RESOURCE, indicators)
        self.assertIn("https://drive.example.com/v2", indicators)
        self.assertIn("urn:agent-clouddrive:internal:worker", indicators)

        self.assertEqual(len(fake.applications), 4)
        self.assertEqual(len(fake.organization_scopes), 3)
        self.assertEqual(len(fake.organization_roles), 4)
        self.assertEqual({role["type"] for role in fake.organization_roles},
                         {"User", "MachineToMachine"})
        for application in fake.applications:
            secrets = fake.application_secrets[application["id"]]
            self.assertEqual([secret["name"] for secret in secrets], [provision.APP_SECRET_NAME])
        provisioner = next(app for app in fake.applications if app["name"].endswith("Provisioner"))
        self.assertIn("management-role", fake.application_roles[provisioner["id"]])
        agent = next(app for app in fake.applications if app["isThirdParty"])
        self.assertEqual(len(fake.consent[agent["id"]]["resource"]), 7)
        self.assertIn("urn:logto:scope:organizations", fake.consent[agent["id"]]["user"])

    def test_reconcile_repairs_drifted_role_scope_sets(self):
        fake = FakeLogto()
        state = self.state()
        with tempfile.TemporaryDirectory() as directory:
            secrets_file = Path(directory) / "secrets.json"
            provision.reconcile(fake, state, provision.DEFAULT_MANAGEMENT_RESOURCE, secrets_file)
            role = next(item for item in fake.organization_roles if item["name"] == "drive-viewer")
            fake.organization_role_resource_scopes[role["id"]] = ["unexpected-scope-id"]
            changes = provision.reconcile(
                fake, state, provision.DEFAULT_MANAGEMENT_RESOURCE, secrets_file
            )
            self.assertIn("replace API resource scopes for role drive-viewer", changes)
            self.assertNotIn("unexpected-scope-id", fake.organization_role_resource_scopes[role["id"]])

    def test_reconcile_refuses_admin_tenant(self):
        fake = FakeLogto()
        for resource in fake.resources:
            resource["tenantId"] = "admin"
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(provision.ProvisionError) as raised:
                provision.reconcile(
                    fake,
                    self.state(),
                    provision.DEFAULT_MANAGEMENT_RESOURCE,
                    Path(directory) / "secrets.json",
                )
            self.assertIn("default tenant", str(raised.exception))

    def test_plan_has_no_secret_values(self):
        state = self.state()
        plan = "\n".join(provision.planned_operations(state, Path("/tmp/does-not-matter.json")))
        self.assertIn("https://drive.example.com/v2", plan)
        self.assertIn("drive-owner", plan)
        self.assertIn("third-party", plan)
        self.assertNotIn("client_secret", plan.lower())
        self.assertNotIn("fake-secret", plan)

    def test_load_dotenv_preserves_process_environment(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / ".env"
            path.write_text("A=from-file\nB='quoted'\n# comment\n")
            with mock.patch.dict(os.environ, {"A": "from-env"}, clear=False):
                provision.load_dotenv(path)
                self.assertEqual(os.environ["A"], "from-env")
                self.assertEqual(os.environ["B"], "quoted")

    def test_private_credential_file_mode_is_enforced(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "credential"
            path.write_text("secret-value\n")
            path.chmod(0o644)
            with self.assertRaises(provision.ProvisionError) as raised:
                provision.read_private_file(path, "Management API token")
            self.assertIn("0600", str(raised.exception))
            path.chmod(0o600)
            self.assertEqual(
                provision.read_private_file(path, "Management API token"),
                "secret-value",
            )

    def test_cli_dry_run_needs_no_credentials_or_network(self):
        environment = {
            key: value for key, value in os.environ.items()
            if not key.startswith("LOGTO_MANAGEMENT_")
        }
        with tempfile.TemporaryDirectory() as directory:
            secrets_file = Path(directory) / "never-written.json"
            result = subprocess.run(
                [
                    sys.executable, str(HERE.parent / "provision.py"),
                    "--dry-run",
                    "--public-url", "https://drive.example.com",
                    "--secrets-file", str(secrets_file),
                ],
                capture_output=True,
                text=True,
                env=environment,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("PLAN (offline", result.stdout)
            self.assertIn("https://drive.example.com/v2", result.stdout)
            self.assertNotIn("client_secret", result.stdout.lower())
            self.assertNotIn("Authorization", result.stdout)
            self.assertFalse(secrets_file.exists())

    def test_management_api_accepts_text_created_response(self):
        class TextResponse:
            headers = mock.Mock(get_content_type=lambda: "text/plain")

            def read(self):
                return b"Created"

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

        api = provision.ManagementAPI("http://logto.invalid", "fake-token")
        with mock.patch("urllib.request.urlopen", return_value=TextResponse()):
            self.assertIsNone(api.assign_user_consent_scopes("app", {"userScopes": ["profile"]}))

    def test_management_api_parses_json_responses(self):
        class JsonResponse:
            headers = mock.Mock(get_content_type=lambda: "application/json")

            def read(self):
                return b'[{"id":"one"}]'

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

        api = provision.ManagementAPI("http://logto.invalid", "fake-token")
        with mock.patch("urllib.request.urlopen", return_value=JsonResponse()):
            self.assertEqual(api.list_resources(), [{"id": "one"}])

    def test_fetch_issuer_reads_discovery(self):
        class DiscoveryResponse:
            headers = mock.Mock(get_content_type=lambda: "application/json")

            def read(self):
                return b'{"issuer":"https://drive.example.com/oidc/"}'

            def __enter__(self):
                return self

            def __exit__(self, *_args):
                return False

        with mock.patch("urllib.request.urlopen", return_value=DiscoveryResponse()):
            self.assertEqual(
                provision.fetch_issuer("http://logto.invalid"),
                "https://drive.example.com/oidc",
            )

    def test_cli_rejects_http_public_url_and_public_management_url(self):
        result = subprocess.run(
            [sys.executable, str(HERE.parent / "provision.py"), "--dry-run",
             "--public-url", "http://drive.example.com"],
            capture_output=True, text=True,
        )
        self.assertNotEqual(result.returncode, 0)
        result = subprocess.run(
            [sys.executable, str(HERE.parent / "provision.py"), "--dry-run",
             "--public-url", "https://drive.example.com",
             "--management-url", "https://drive.example.com"],
            capture_output=True, text=True,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("internal Logto Core", result.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
