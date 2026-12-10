"""Tests for instance.py, with the standard library only: python3 -m unittest deploy/instance_test.py"""

import importlib.util
import json
import os
import stat
import tempfile
import unittest
from pathlib import Path
from unittest import mock

spec = importlib.util.spec_from_file_location("instance", Path(__file__).with_name("instance.py"))
instance = importlib.util.module_from_spec(spec)
spec.loader.exec_module(instance)

LB = "lb.example.elb.amazonaws.com"


class Names(unittest.TestCase):
    def test_good_names(self):
        for n in ("acme", "acme-labs", "a1b", "x" * 32):
            self.assertEqual(instance.check_name(n), n)

    def test_bad_names(self):
        for n in ("", "ab", "Acme", "1acme", "acme-", "ac--me", "a.b", "a/b", "x" * 33, "acme_labs", "mcp", "www"):
            with self.assertRaises(instance.Failed, msg=n):
                instance.check_name(n)

    def test_address_of_a_new_instance_is_its_name_under_the_zone(self):
        with tempfile.TemporaryDirectory() as d:
            i = instance.Instance("acme", Path(d))
            self.assertEqual(i.host, "acme.myllra.io")
            self.assertEqual(i.public_url, "https://acme.myllra.io")
            self.assertEqual(i.dir, Path(d) / "acme")

    def test_the_first_instance_keeps_its_own_address(self):
        with tempfile.TemporaryDirectory() as d:
            self.assertEqual(instance.Instance("myller", Path(d)).host, "sourceful.myllra.io")

    def test_no_name_means_the_first_instance(self):
        self.assertEqual(instance.parse(["status"]), ("status", "myller", {"wait": False, "tail": 50}))


class Parse(unittest.TestCase):
    def test_commands(self):
        self.assertEqual(instance.parse(["add", "acme"])[:2], ("add", "acme"))
        self.assertEqual(instance.parse(["redeploy", "acme", "--wait"])[2]["wait"], True)
        self.assertEqual(instance.parse(["logs", "100", "acme"])[1:], ("acme", {"wait": False, "tail": 100}))
        self.assertEqual(instance.parse(["upgrade-all"])[:2], ("upgrade-all", None))

    def test_mistakes(self):
        for argv in ([], ["nope"], ["add"], ["add", "A b"], ["list", "x"], ["status", "a", "b"]):
            with self.assertRaises(instance.Failed, msg=argv):
                instance.parse(argv)


class Secrets(unittest.TestCase):
    def test_made_once_private_and_read_back(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / "x" / "admin-token"
            with mock.patch("builtins.print"):
                first = instance.read_or_create_secret(p, "a token")
            self.assertEqual(len(first), 64)
            self.assertEqual(stat.S_IMODE(p.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(p.parent.stat().st_mode), 0o700)
            self.assertEqual(instance.read_or_create_secret(p, "a token"), first)

    def test_a_short_secret_is_refused_not_replaced(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / "t"
            p.write_text("short\n")
            with self.assertRaises(instance.Failed):
                instance.read_or_create_secret(p, "a token")
            self.assertEqual(p.read_text(), "short\n")

    def test_runtime_values_hold_the_address_and_the_secrets(self):
        with tempfile.TemporaryDirectory() as d, mock.patch("builtins.print"):
            i = instance.Instance("acme", Path(d))
            v = instance.runtime_values(i)
            self.assertEqual(v["MYLLRA_PUBLIC_URL"], "https://acme.myllra.io")
            self.assertEqual(v["MYLLRA_CANONICAL_URL"], "https://acme.myllra.io")
            self.assertEqual(v["MYLLRA_TRUST_PROXY"], "true")
            self.assertEqual(instance.runtime_values(i), v)


class SyncMakesNoSecrets(unittest.TestCase):
    def test_without_secret_files_sync_sends_only_the_address(self):
        with tempfile.TemporaryDirectory() as d:
            i = instance.Instance("acme", Path(d))
            v = instance.runtime_values(i, make_secrets=False)
            self.assertEqual(sorted(v), ["MYLLRA_CANONICAL_URL", "MYLLRA_PUBLIC_URL", "MYLLRA_TRUST_PROXY"])
            self.assertFalse(i.dir.exists())

    def test_with_secret_files_sync_sends_the_same_values(self):
        with tempfile.TemporaryDirectory() as d, mock.patch("builtins.print"):
            i = instance.Instance("acme", Path(d))
            made = instance.runtime_values(i)
            self.assertEqual(instance.runtime_values(i, make_secrets=False), made)


class ExtraEnv(unittest.TestCase):
    def inst(self, d, text):
        i = instance.Instance("acme", Path(d))
        i.dir.mkdir(parents=True)
        i.extra_env_file.write_text(text)
        return i

    def test_an_instances_own_settings_are_pushed_with_the_rest(self):
        with tempfile.TemporaryDirectory() as d, mock.patch("builtins.print"):
            i = self.inst(d, "# sign-in\nMYLLRA_OAUTH_ISSUER=https://idp.example.com/t/v2.0\n\nMYLLRA_OAUTH_MAX_TOKEN_AGE_SECS = 5400\n")
            v = instance.runtime_values(i)
            self.assertEqual(v["MYLLRA_OAUTH_ISSUER"], "https://idp.example.com/t/v2.0")
            self.assertEqual(v["MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS"], "5400")
            self.assertEqual(v["MYLLRA_PUBLIC_URL"], "https://acme.myllra.io")

    def test_secrets_and_the_instances_address_are_not_set_from_the_file(self):
        for line in ("MYLLRA_GOOGLE_CLIENT_SECRET=x", "MYLLRA_ADMIN_TOKEN=x", "MYLLRA_ENCRYPTION_KEY=x",
                     "MYLLRA_PUBLIC_URL=https://x.example.com", "NOT_MYLLRA=1", "MYLLRA_X"):
            with tempfile.TemporaryDirectory() as d:
                with self.assertRaises(instance.Failed, msg=line):
                    instance.extra_values(self.inst(d, line + "\n"))

    def test_no_file_no_settings(self):
        with tempfile.TemporaryDirectory() as d:
            self.assertEqual(instance.extra_values(instance.Instance("acme", Path(d))), {})


class Dns(unittest.TestCase):
    def setUp(self):
        self.i = instance.Instance("acme", Path("/nonexistent"))
        os.environ.pop("CLOUDFLARE_API_TOKEN", None)
        os.environ["MYLLRA_LB_HOST"] = LB

    def test_a_record_that_is_right_is_left_alone(self):
        with mock.patch.object(instance, "doh", return_value=[LB]), mock.patch.object(instance, "cloudflare") as cf, \
                mock.patch("builtins.print"):
            instance.ensure_dns(self.i)
            cf.assert_not_called()

    def test_a_record_that_points_elsewhere_is_never_changed(self):
        os.environ["CLOUDFLARE_API_TOKEN"] = "t"
        with mock.patch.object(instance, "doh", return_value=["other.example.com"]), \
                mock.patch.object(instance, "cloudflare") as cf:
            with self.assertRaises(instance.Failed):
                instance.ensure_dns(self.i)
            cf.assert_not_called()

    def test_without_a_token_it_says_which_record_to_make(self):
        with mock.patch.object(instance, "doh", return_value=[]):
            with self.assertRaises(instance.Failed) as e:
                instance.ensure_dns(self.i)
        self.assertIn(f"CNAME  acme.myllra.io  ->  {LB}", str(e.exception))

    def test_it_makes_a_grey_cloud_cname(self):
        os.environ["CLOUDFLARE_API_TOKEN"] = "t"
        calls = []

        def cf(token, method, path, body=None):
            calls.append((method, path, body))
            if path.startswith("/zones?name"):
                return {"result": [{"id": "z1"}]}
            return {"result": []}

        with mock.patch.object(instance, "doh", return_value=[]), mock.patch.object(instance, "cloudflare", cf), \
                mock.patch("builtins.print"):
            instance.ensure_dns(self.i)
        self.assertEqual(calls[-1], ("POST", "/zones/z1/dns_records", {
            "type": "CNAME", "name": "acme.myllra.io", "content": LB, "ttl": 300, "proxied": False}))

    def test_another_kind_of_record_under_the_name_stops_it(self):
        os.environ["CLOUDFLARE_API_TOKEN"] = "t"

        def cf(token, method, path, body=None):
            if path.startswith("/zones?name"):
                return {"result": [{"id": "z1"}]}
            return {"result": [{"type": "A"}]}

        with mock.patch.object(instance, "doh", return_value=[]), mock.patch.object(instance, "cloudflare", cf):
            with self.assertRaises(instance.Failed):
                instance.ensure_dns(self.i)


class Launcher(unittest.TestCase):
    def test_slugs_and_repo_of_a_deployment(self):
        listing = "2 deployment(s):\n  - alpha                    ready      https://alpha.launch.sourceful.dev/\n  - beta  failed  https://x/"
        self.assertEqual(instance.slugs_in_listing(listing), ["alpha", "beta"])
        self.assertTrue(instance.builds_this_repo("slug: a\ngit:            https://github.com/srcfl/myllra@launch"))
        self.assertTrue(instance.builds_this_repo("git: https://github.com/srcfl/myllra.git@launch"))
        self.assertFalse(instance.builds_this_repo("git: https://github.com/srcfl/myllra-extra@launch"))
        self.assertFalse(instance.builds_this_repo("git: https://github.com/srcfl/other@main"))

    def test_observed_state(self):
        self.assertEqual(instance.extract_observed_state("observed_state: Ready\nx"), "ready")
        self.assertEqual(instance.extract_observed_state('{"observed_state": "failed"}'), "failed")
        self.assertIsNone(instance.extract_observed_state("nothing"))


class FirstAdmin(unittest.TestCase):
    def fake(self, existing_people=(), existing_agent=False, log=None):
        log = log if log is not None else []

        def run(inst, *args):
            log.append(args)
            if args[:3] == ("admin", "person", "list"):
                agents = [{"handle": "owner-agent"}] if existing_agent else []
                return json.dumps({"persons": [{"handle": h, "agents": agents} for h in existing_people]})
            if args[:3] == ("admin", "key", "add"):
                return "myllra_sk_" + "a" * 40 + "\n"
            return ""

        return run, log

    def test_made_from_nothing_and_key_in_a_private_file(self):
        with tempfile.TemporaryDirectory() as d, mock.patch("builtins.print"):
            i = instance.Instance("acme", Path(d))
            run, log = self.fake()
            instance.ensure_first_admin(i, run)
            self.assertTrue(i.first_key_file.read_text().startswith("myllra_sk_"))
            self.assertEqual(stat.S_IMODE(i.first_key_file.stat().st_mode), 0o600)
            self.assertIn(("admin", "person", "add", "owner", "--name", "acme owner"), log)

    def test_run_again_makes_nothing_and_keeps_the_key(self):
        with tempfile.TemporaryDirectory() as d, mock.patch("builtins.print"):
            i = instance.Instance("acme", Path(d))
            run, _ = self.fake()
            instance.ensure_first_admin(i, run)
            before = i.first_key_file.read_text()
            run2, log2 = self.fake(existing_people=["owner"], existing_agent=True)
            instance.ensure_first_admin(i, run2)
            self.assertEqual(i.first_key_file.read_text(), before)
            self.assertFalse(any(a[:3] == ("admin", "key", "add") for a in log2))
            self.assertFalse(any(a[:3] == ("admin", "person", "add") for a in log2))
            self.assertFalse(any(a[:3] == ("admin", "agent", "add") for a in log2))

    def test_something_that_is_not_a_key_is_not_saved(self):
        with tempfile.TemporaryDirectory() as d, mock.patch("builtins.print"):
            i = instance.Instance("acme", Path(d))
            run = lambda inst, *a: "{}" if a[:3] == ("admin", "person", "list") else "oops"  # noqa: E731
            with self.assertRaises(instance.Failed):
                instance.ensure_first_admin(i, run)
            self.assertFalse(i.first_key_file.exists())


if __name__ == "__main__":
    unittest.main()
