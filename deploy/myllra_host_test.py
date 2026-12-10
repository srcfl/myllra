import importlib.util
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("myllra_host", Path(__file__).with_name("myllra_host.py"))
h = importlib.util.module_from_spec(spec)
spec.loader.exec_module(h)

PW = "ab" * 32
ORG = {"name": "acme-co", "host": "acme-co.myllra.io", "port": 9110, "order": 5,
       "env": {"MYLLRA_GOOGLE_CLIENT_ID": "id.apps.googleusercontent.com"}}


class Names(unittest.TestCase):
    def test_good_names(self):
        for n in ("demo", "acme-co", "a1b"):
            self.assertEqual(h.check_name(n), n)

    def test_bad_names(self):
        for n in ("Demo", "a", "-ab", "ab-", "a--b", "a_b", "x" * 40, "a b", "ab;rm"):
            with self.assertRaises(h.Failed, msg=n):
                h.check_name(n)

    def test_db_name(self):
        self.assertEqual(h.db_name("acme-co"), "myllra_acme_co")


class Database(unittest.TestCase):
    def test_url_verifies_the_server(self):
        url = h.database_url("acme-co", PW, "db.example")
        self.assertEqual(url, f"postgres://myllra_acme_co:{PW}@db.example:5432/myllra_acme_co"
                              "?sslmode=verify-full&sslrootcert=/etc/myllra/rds-ca.pem")

    def test_password_must_be_hex(self):
        for bad in ("short", "x" * 64, PW + "'"):
            with self.assertRaises(h.Failed):
                h.database_url("demo", bad, "db")
            with self.assertRaises(h.Failed):
                h.db_sql("demo", bad)

    def test_sql_makes_role_and_owned_database(self):
        sql = h.db_sql("acme-co", PW)
        self.assertIn("ON_ERROR_STOP", sql)
        self.assertIn(f"CREATE ROLE myllra_acme_co LOGIN PASSWORD '{PW}'", sql)
        self.assertIn(f"ALTER ROLE myllra_acme_co LOGIN PASSWORD '{PW}'", sql)
        self.assertIn("CREATE DATABASE myllra_acme_co OWNER myllra_acme_co", sql)
        self.assertIn("REVOKE ALL ON DATABASE myllra_acme_co FROM PUBLIC", sql)


class Env(unittest.TestCase):
    def secrets(self, **extra):
        return {"DB_PASSWORD": PW, "MYLLRA_ADMIN_TOKEN": "t" * 64, **extra}

    def test_env_from_name_address_and_secrets(self):
        env = h.org_env(ORG, self.secrets(), "db.example", "https://api.github.com/repos/srcfl/myllra/releases/latest")
        self.assertEqual(env["MYLLRA_PUBLIC_URL"], "https://acme-co.myllra.io")
        self.assertEqual(env["MYLLRA_CANONICAL_URL"], "https://acme-co.myllra.io")
        self.assertEqual(env["MYLLRA_TRUST_PROXY"], "1")
        self.assertEqual(env["MYLLRA_ADMIN_TOKEN"], "t" * 64)
        self.assertEqual(env["MYLLRA_GOOGLE_CLIENT_ID"], "id.apps.googleusercontent.com")
        self.assertTrue(env["DATABASE_URL"].startswith("postgres://myllra_acme_co:"))
        self.assertIn("MYLLRA_RELEASES_URL", env)
        self.assertNotIn("DB_PASSWORD", env)

    def test_reserved_settings_are_refused(self):
        for k in ("DATABASE_URL", "MYLLRA_PUBLIC_URL", "PORT"):
            with self.assertRaises(h.Failed, msg=k):
                h.org_env(ORG, self.secrets(**{k: "x"}), "db", "")

    def test_odd_keys_and_newlines_are_refused(self):
        for k, v in (("lower", "x"), ("A-B", "x"), ("GOOD", "a\nEVIL=1")):
            with self.assertRaises(h.Failed, msg=k):
                h.org_env(ORG, self.secrets(**{k: v}), "db", "")

    def test_env_file(self):
        self.assertEqual(h.env_file({"B": "2", "A": "1"}), "A=1\nB=2\n")


class BlueGreen(unittest.TestCase):
    def test_ports_and_colors(self):
        self.assertEqual(h.port_of(ORG, "blue"), 9110)
        self.assertEqual(h.port_of(ORG, "green"), 9111)
        self.assertEqual(h.other("blue"), "green")
        self.assertEqual(h.other("green"), "blue")

    def test_canary_first(self):
        orgs = [{"name": "b"}, {"name": "a", "order": 200}, {"name": "sourceful", "order": 1}]
        self.assertEqual([o["name"] for o in h.sort_orgs(orgs)], ["sourceful", "b", "a"])


class Caddy(unittest.TestCase):
    def test_one_site_per_address(self):
        text = h.caddyfile({"b.myllra.io": 9111, "a.myllra.io": 9100})
        self.assertLess(text.index("a.myllra.io {"), text.index("b.myllra.io {"))
        self.assertIn("reverse_proxy 127.0.0.1:9100", text)
        self.assertIn("reverse_proxy 127.0.0.1:9111", text)
        self.assertIn("flush_interval -1", text)
        self.assertNotIn("encode", text)

    def test_no_orgs(self):
        self.assertNotIn("reverse_proxy", h.caddyfile({}))


class Main(unittest.TestCase):
    def test_deploy_needs_a_full_sha(self):
        self.assertEqual(h.main(["deploy", "abc"]), 1)

    def test_unknown_command(self):
        self.assertEqual(h.main(["nope"]), 2)


if __name__ == "__main__":
    unittest.main()
