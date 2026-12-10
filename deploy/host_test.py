import importlib.util
import json
import os
import stat
import tempfile
import unittest
from pathlib import Path
from unittest import mock

spec = importlib.util.spec_from_file_location("host", Path(__file__).with_name("host.py"))
host = importlib.util.module_from_spec(spec)
spec.loader.exec_module(host)


class Names(unittest.TestCase):
    def test_reserved(self):
        for n in ("mcp", "www", "caddy"):
            with self.assertRaises(host.Failed):
                host.check_name(n)

    def test_ok(self):
        self.assertEqual(host.check_name("demo"), "demo")


class Ports(unittest.TestCase):
    def test_first(self):
        self.assertEqual(host.next_port([]), host.FIRST_PORT)

    def test_after_the_highest(self):
        self.assertEqual(host.next_port([{"port": 9100}, {"port": 9130}, {"port": 9110}]), 9140)


class Secrets(unittest.TestCase):
    def test_new(self):
        s = host.new_secrets()
        self.assertEqual(set(s), {"DB_PASSWORD", "MYLLRA_ADMIN_TOKEN", "MYLLRA_ENCRYPTION_KEY"})
        self.assertTrue(all(len(v) == 64 for v in s.values()))
        self.assertNotEqual(s["MYLLRA_ADMIN_TOKEN"], s["MYLLRA_ENCRYPTION_KEY"])

    def test_from_dir_keeps_the_old_keys(self):
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / "admin-token").write_text("a" * 64 + "\n")
            (Path(d) / "encryption-key").write_text("e" * 64 + "\n")
            s = host.new_secrets(Path(d))
        self.assertEqual(s["MYLLRA_ADMIN_TOKEN"], "a" * 64)
        self.assertEqual(s["MYLLRA_ENCRYPTION_KEY"], "e" * 64)
        self.assertEqual(len(s["DB_PASSWORD"]), 64)

    def test_from_dir_refuses_a_short_key(self):
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / "admin-token").write_text("short")
            (Path(d) / "encryption-key").write_text("e" * 64)
            with self.assertRaises(host.Failed):
                host.new_secrets(Path(d))

    def test_keep_locally_is_private_and_never_overwrites(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.dict(os.environ, {"MYLLRA_INSTANCES_DIR": d}):
            host.keep_locally("demo", {"MYLLRA_ADMIN_TOKEN": "a" * 64, "MYLLRA_ENCRYPTION_KEY": "e" * 64})
            host.keep_locally("demo", {"MYLLRA_ADMIN_TOKEN": "b" * 64, "MYLLRA_ENCRYPTION_KEY": "f" * 64})
            f = Path(d) / "demo" / "admin-token"
            self.assertEqual(f.read_text().strip(), "a" * 64)
            self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o600)


class Dns(unittest.TestCase):
    def test_already_right(self):
        with mock.patch.object(host, "doh", side_effect=lambda n, t: [] if t == "CNAME" else ["1.2.3.4"]):
            self.assertTrue(host.ensure_dns("demo.myllra.io", "1.2.3.4"))

    def test_points_elsewhere(self):
        with mock.patch.object(host, "doh", side_effect=lambda n, t: [] if t == "CNAME" else ["9.9.9.9"]):
            with self.assertRaises(host.Failed):
                host.ensure_dns("demo.myllra.io", "1.2.3.4")

    def test_a_cname_is_not_touched(self):
        with mock.patch.object(host, "doh", side_effect=lambda n, t: ["lb.example"] if t == "CNAME" else []):
            with self.assertRaises(host.Failed):
                host.ensure_dns("sourceful.myllra.io", "1.2.3.4")

    def test_missing_without_token_or_cf_names_the_record(self):
        with mock.patch.object(host, "doh", return_value=[]), mock.patch.dict(os.environ, {"CLOUDFLARE_API_TOKEN": ""}), \
                mock.patch.object(host.shutil, "which", return_value=None):
            self.assertFalse(host.ensure_dns("demo.myllra.io", "1.2.3.4"))

    def test_cf_makes_the_record(self):
        calls = []

        def run(args, **kw):
            calls.append(args)
            out = "[]" if args[3] == "list" else "{}"
            return mock.Mock(returncode=0, stdout=out, stderr="")

        rec = {"type": "A", "name": "demo.myllra.io", "content": "1.2.3.4", "ttl": 300, "proxied": False}
        self.assertTrue(host.dns_with_cf(rec, run=run))
        self.assertEqual(calls[1][:6], ["cf", "dns", "records", "create", "-z", "myllra.io"])
        self.assertEqual(json.loads(calls[1][-1])["proxied"], False)

    def test_cf_never_changes_a_record(self):
        def run(args, **kw):
            return mock.Mock(returncode=0, stdout='[{"type":"A"}]', stderr="")

        with self.assertRaises(host.Failed):
            host.dns_with_cf({"name": "demo.myllra.io", "content": "1.2.3.4"}, run=run)


class FirstAdmin(unittest.TestCase):
    def test_makes_person_agent_and_key_file(self):
        calls = []

        def run(h, token, *args):
            calls.append(args[:3])
            if args[:3] == ("admin", "person", "list"):
                return json.dumps({"persons": []})
            if args[:3] == ("admin", "key", "add"):
                return "myllra_sk_test\n"
            return ""

        with tempfile.TemporaryDirectory() as d, mock.patch.dict(os.environ, {"MYLLRA_INSTANCES_DIR": d}):
            (Path(d) / "demo").mkdir()
            host.ensure_first_admin("demo", "demo.myllra.io", "t", run=run)
            key = Path(d) / "demo" / "first-key"
            self.assertEqual(key.read_text().strip(), "myllra_sk_test")
            self.assertEqual(stat.S_IMODE(key.stat().st_mode), 0o600)
        self.assertIn(("admin", "person", "add"), calls)
        self.assertIn(("admin", "agent", "add"), calls)


if __name__ == "__main__":
    unittest.main()
