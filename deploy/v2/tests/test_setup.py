from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
SETUP = HERE.parent / "setup.py"


class SetupTests(unittest.TestCase):
    def run_setup(self, directory, *arguments):
        return subprocess.run(
            [sys.executable, str(SETUP), "--directory", str(directory), *arguments],
            capture_output=True,
            text=True,
        )

    def test_setup_is_idempotent_and_does_not_print_secrets(self):
        if shutil.which("openssl") is None:
            self.skipTest("openssl is required for the self-signed local fixture")
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            first = self.run_setup(
                path, "--self-signed", "--public-url", "https://drive.localhost"
            )
            self.assertEqual(first.returncode, 0, first.stderr)
            secret_names = ("postgres_password", "logto_db_password", "logto_db_url",
                            "clouddrive_db_url", "tls_private_key",
                            "v2_s3_access_key", "v2_s3_secret_key",
                            "v2_meili_master_key", "v2_nats_token", "bff_session_key")
            before = {name: (path / "secrets" / name).read_bytes() for name in secret_names}
            for name in secret_names:
                self.assertEqual((path / "secrets" / name).stat().st_mode & 0o777, 0o600)
            self.assertEqual((path / "secrets").stat().st_mode & 0o777, 0o700)
            self.assertEqual((path / ".env").stat().st_mode & 0o777, 0o600)

            second = self.run_setup(
                path, "--self-signed", "--public-url", "https://drive.localhost"
            )
            self.assertEqual(second.returncode, 0, second.stderr)
            after = {name: (path / "secrets" / name).read_bytes() for name in secret_names}
            self.assertEqual(before, after)

            postgres_password = before["postgres_password"].decode().strip()
            v2_nats_token = before["v2_nats_token"].decode().strip()
            self.assertNotIn(postgres_password, first.stdout)
            self.assertNotIn(postgres_password, first.stderr)
            self.assertNotIn(postgres_password, second.stdout)
            self.assertNotIn(postgres_password, second.stderr)
            self.assertNotIn(v2_nats_token, first.stdout)
            self.assertNotIn(v2_nats_token, first.stderr)

            env = (path / ".env").read_text()
            self.assertIn("DRIVE_PUBLIC_URL=https://drive.localhost", env)
            self.assertIn("DRIVE_PUBLIC_HOST=drive.localhost", env)
            self.assertIn("DRIVE_BFF_SESSION_KEY_FILE=" + str((path / "secrets" / "bff_session_key").resolve()), env)
            self.assertIn("LOGTO_DB_USER=logto", env)
            self.assertIn("POSTGRES_USER=clouddrive", env)
            self.assertIn("DRIVE_V2_S3_BUCKET=drive-v2", env)
            self.assertIn("DRIVE_V2_MEILI_INDEX=drive-v2", env)
            self.assertIn("DRIVE_V2_NATS_STREAM=DRIVE_V2", env)
            self.assertIn("DRIVE_V2_NATS_SUBJECT_PREFIX=drive.v2", env)
            self.assertNotIn(postgres_password, env)
            self.assertNotIn(v2_nats_token, env)

            gateway = (path / "generated" / "nginx.conf").read_text()
            self.assertIn("server_name drive.localhost;", gateway)
            self.assertIn("http://clouddrive-web:8080", gateway)
            self.assertIn("http://logto:3001", gateway)
            self.assertFalse(any(token in gateway for token in (
                "__PUBLIC_HOST__", "__DRIVE_WEB_UPSTREAM__",
                "__DRIVE_API_UPSTREAM__", "__LOGTO_CORE_UPSTREAM__",
            )))

            check = self.run_setup(path, "--check")
            self.assertEqual(check.returncode, 0, check.stderr)

    def test_setup_requires_https_and_tls_material(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.run_setup(Path(directory), "--public-url", "http://drive.example.com")
            self.assertNotEqual(result.returncode, 0)
            result = self.run_setup(Path(directory), "--public-url", "https://drive.example.com")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("HTTPS requires", result.stderr)

    def test_check_rejects_stale_gateway_render(self):
        if shutil.which("openssl") is None:
            self.skipTest("openssl is required for the self-signed local fixture")
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            self.assertEqual(
                self.run_setup(path, "--self-signed", "--public-url", "https://drive.localhost").returncode,
                0,
            )
            rendered = path / "generated" / "nginx.conf"
            rendered.chmod(0o600)
            rendered.write_text("# stale\n" + rendered.read_text())
            result = self.run_setup(path, "--check")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("older gateway template", result.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
