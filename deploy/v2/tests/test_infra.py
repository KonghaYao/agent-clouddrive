import re
from pathlib import Path
import unittest

HERE = Path(__file__).resolve().parent
COMPOSE = HERE.parent / "compose.yaml"
ENV_EXAMPLE = HERE.parent / ".env.example"
RUSTFS_INIT = HERE.parent / "rustfs" / "init_bucket.py"
NATS_CONFIG = HERE.parent / "nats" / "nats.conf"


def section(text: str, name: str) -> str:
    match = re.search(rf"^{re.escape(name)}:\s*$", text, re.MULTILINE)
    if not match:
        raise AssertionError(f"missing top-level section {name}")
    rest = text[match.end():]
    next_top = re.search(r"^\S", rest, re.MULTILINE)
    return rest[:next_top.start()] if next_top else rest


def service(text: str, name: str) -> str:
    services = section(text, "services")
    match = re.search(
        rf"^  {re.escape(name)}:\n(.*?)(?=^  [A-Za-z0-9_.-]+:|\Z)",
        services,
        re.MULTILINE | re.DOTALL,
    )
    if not match:
        raise AssertionError(f"missing service {name}")
    return match.group(0)


class InfrastructureStaticTests(unittest.TestCase):
    def setUp(self):
        self.text = COMPOSE.read_text()
        self.env = ENV_EXAMPLE.read_text()
        self.rustfs_init = RUSTFS_INIT.read_text()
        self.nats = NATS_CONFIG.read_text()

    def test_services_and_v2_volumes_exist(self):
        for name in ("rustfs-v2", "s3-init-v2", "meilisearch-v2", "nats-v2", "init-volumes-v2"):
            with self.subTest(service=name):
                self.assertIn(name, section(self.text, "services"))
        volumes = section(self.text, "volumes")
        for name in ("rustfs-v2", "rustfs-logs-v2", "meili-v2", "nats-v2"):
            with self.subTest(volume=name):
                self.assertIn(f"  {name}:\n", volumes)

    def test_data_plane_services_have_no_host_ports(self):
        for name in ("rustfs-v2", "s3-init-v2", "meilisearch-v2", "nats-v2", "init-volumes-v2"):
            with self.subTest(service=name):
                self.assertNotIn("ports:", service(self.text, name))

    def test_data_plane_services_use_backend_only(self):
        for name in ("rustfs-v2", "meilisearch-v2", "nats-v2"):
            with self.subTest(service=name):
                block = service(self.text, name)
                self.assertIn("networks: [backend]", block)
                self.assertNotIn("edge", block)

    def test_v2_names_are_distinct_from_v1(self):
        self.assertIn("DRIVE_V2_S3_BUCKET=drive-v2", self.env)
        self.assertIn("DRIVE_V2_MEILI_INDEX=drive-v2", self.env)
        self.assertIn("DRIVE_V2_NATS_STREAM=DRIVE_V2", self.env)
        self.assertIn("DRIVE_V2_NATS_SUBJECT_PREFIX=drive.v2", self.env)
        self.assertNotIn("DRIVE_NATS_STREAM=CLOUDDRIVE", self.env)
        self.assertNotIn("DRIVE_MEILI_INDEX=clouddrive", self.env)
        self.assertNotIn("clouddrive-originals", self.rustfs_init)
        self.assertNotIn("clouddrive-artifacts", self.rustfs_init)
        self.assertIn('"drive-v2"', self.rustfs_init)

    def test_data_plane_secrets_are_file_based(self):
        secrets = section(self.text, "secrets")
        for name in ("v2_s3_access_key", "v2_s3_secret_key",
                     "v2_meili_master_key", "v2_nats_token"):
            with self.subTest(secret=name):
                self.assertIn(f"  {name}:\n    file: ./secrets/{name}", secrets)
                self.assertNotIn(f"{name}=", self.text)
        self.assertIn("secrets: [v2_s3_access_key, v2_s3_secret_key]",
                      service(self.text, "rustfs-v2"))
        self.assertIn("secrets: [v2_meili_master_key]",
                      service(self.text, "meilisearch-v2"))
        self.assertIn("secrets: [v2_nats_token]",
                      service(self.text, "nats-v2"))
        self.assertNotIn("RUSTFS_ACCESS_KEY:", service(self.text, "rustfs-v2"))
        self.assertNotIn("MEILI_MASTER_KEY:", service(self.text, "meilisearch-v2"))
        self.assertNotIn("NATS_TOKEN:", service(self.text, "nats-v2"))

    def test_rustfs_init_creates_only_v2_bucket(self):
        block = service(self.text, "s3-init-v2")
        self.assertIn("./rustfs/init_bucket.py:/init.py:ro", block)
        self.assertIn("DRIVE_S3_BUCKET: ${DRIVE_V2_S3_BUCKET:-drive-v2}", block)
        self.assertIn("DRIVE_S3_ACCESS_KEY_FILE: /run/secrets/v2_s3_access_key", block)
        self.assertIn("DRIVE_S3_SECRET_KEY_FILE: /run/secrets/v2_s3_secret_key", block)
        self.assertIn("secrets: [v2_s3_access_key, v2_s3_secret_key]", block)
        self.assertIn("DRIVE_S3_BUCKET", self.rustfs_init)

    def test_meilisearch_uses_v2_volume_and_secret(self):
        block = service(self.text, "meilisearch-v2")
        self.assertIn("meili-v2:/meili_data", block)
        self.assertIn("secrets: [v2_meili_master_key]", block)
        self.assertIn("MEILI_DB_PATH: /meili_data", block)
        self.assertIn("DRIVE_V2_MEILI_INDEX=drive-v2", self.env)

    def test_nats_uses_v2_volume_config_and_secret(self):
        block = service(self.text, "nats-v2")
        self.assertIn("nats-v2:/data", block)
        self.assertIn("./nats/nats.conf:/etc/nats/nats.conf:ro", block)
        self.assertIn("secrets: [v2_nats_token]", block)
        self.assertIn("server_name: clouddrive-v2", self.nats)
        self.assertIn("store_dir: /data/jetstream", self.nats)
        self.assertIn("authorization { token: $NATS_TOKEN }", self.nats)


if __name__ == "__main__":
    unittest.main(verbosity=2)
