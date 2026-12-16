import contextlib
import importlib.util
import io
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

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


class Machine:
    """A host without Docker: which containers are up, what Caddy runs, and what is down for users."""

    def __init__(self, test, orgs=(ORG,)):
        d = tempfile.TemporaryDirectory()
        test.addCleanup(d.cleanup)
        self.state, self.file = d.name, os.path.join(d.name, "Caddyfile")
        self.orgs = [dict(o) for o in orgs]
        self.up, self.images, self.loaded = set(), {}, ""
        self.reloads = []  # what the next reloads do: True works, False fails; then all work
        self.sick = set()  # images that never answer /healthz
        self.outages = []
        for name, value in {"STATE": self.state, "CADDYFILE": self.file, "sh": self.sh, "start": self.start,
                            "running": lambda c: c in self.up, "wait_healthy": self.wait_healthy,
                            "host_config": lambda: {"registry": "ecr/myllra", "caddy_image": "caddy"},
                            "load_orgs": lambda: self.orgs, "ensure_files": lambda cfg: None,
                            "ecr_login": lambda cfg: None, "ensure_db": lambda *a: None,
                            "org_secrets": lambda name: {}}.items():
            p = mock.patch.object(h, name, value)
            p.start()
            test.addCleanup(p.stop)

    def serving(self, org=ORG):
        """The container Caddy sends org's users to, or None."""
        for color in h.COLORS:
            if f"127.0.0.1:{h.port_of(org, color)} " in self.loaded:
                return h.container(org["name"], color)
        return None

    def sh(self, args, stdin=None, check=True):
        if args[:2] in (["docker", "rm"], ["docker", "stop"]):
            if args[-1] in [self.serving(o) for o in self.orgs]:
                self.outages.append(args[-1])
            self.up.discard(args[-1])
        elif args[:2] == ["docker", "exec"] or (args[:2] == ["docker", "run"] and h.CADDY in args):
            if self.reloads and not self.reloads.pop(0):
                raise h.Failed("caddy refused")
            self.up.add(h.CADDY)
            self.loaded = Path(self.file).read_text()
        return ""

    def start(self, cfg, org, color, image):
        self.sh(["docker", "rm", "-f", h.container(org["name"], color)])
        self.up.add(h.container(org["name"], color))
        self.images[h.container(org["name"], color)] = image

    def wait_healthy(self, port, cname, timeout=120):
        if self.images[cname] in self.sick:
            raise h.Failed("not healthy")

    def run(self, *argv):
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            return h.main(list(argv))

    def image(self):
        path = Path(self.state, "image")
        return path.read_text().strip() if path.exists() else None


A, B, C = "a" * 40, "b" * 40, "c" * 40
BLUE, GREEN = "myllra-acme-co-blue", "myllra-acme-co-green"


class Roll(unittest.TestCase):
    def test_each_deploy_takes_the_other_color(self):
        m = Machine(self)
        for sha, color in ((A, BLUE), (B, GREEN), (C, BLUE)):
            self.assertEqual(m.run("deploy", sha), 0)
            self.assertEqual((m.serving(), m.up, m.image()), (color, {color, h.CADDY}, sha))
        self.assertEqual(m.outages, [])

    def test_a_refused_reload_leaves_the_old_one_serving(self):
        m = Machine(self)
        m.run("deploy", A)
        before = Path(m.file).read_text()
        m.reloads = [False]
        self.assertEqual(m.run("deploy", B), 1)
        self.assertEqual((m.serving(), m.up), (BLUE, {BLUE, h.CADDY}))
        self.assertEqual(Path(m.file).read_text(), before)
        # The next deploy, of an image that does not work, must not touch what serves either.
        m.sick = {f"ecr/myllra:{C}"}
        self.assertEqual(m.run("deploy", C), 1)
        self.assertEqual((m.serving(), m.up, m.outages), (BLUE, {BLUE, h.CADDY}, []))
        self.assertEqual(m.run("deploy", B), 0)
        self.assertEqual((m.serving(), m.up, m.outages), (GREEN, {GREEN, h.CADDY}, []))

    def test_both_stay_up_when_caddy_takes_neither_file(self):
        m = Machine(self)
        m.run("deploy", A)
        # A machine without the file that says which color serves.
        m.run("deploy", B)
        os.remove(os.path.join(m.state, "acme-co.active"))
        m.reloads = [False, False]
        self.assertEqual(m.run("deploy", C), 1)
        self.assertEqual((m.serving(), m.up), (GREEN, {BLUE, GREEN, h.CADDY}))
        self.assertEqual(m.run("deploy", C), 0)
        self.assertEqual((m.serving(), m.up, m.outages), (BLUE, {BLUE, h.CADDY}, []))

    def test_a_first_roll_that_caddy_refuses_leaves_nothing_behind(self):
        m = Machine(self)
        m.reloads = [False]
        self.assertEqual(m.run("deploy", A), 1)
        self.assertEqual((m.up, m.image(), os.path.exists(m.file)), (set(), None, False))
        self.assertFalse(os.path.exists(os.path.join(m.state, "acme-co.active")))
        self.assertEqual(m.run("deploy", A), 0)
        self.assertEqual(m.serving(), BLUE)

    def test_up_starts_the_last_image_the_canary_ran(self):
        new = {"name": "new-co", "host": "new-co.myllra.io", "port": 9120, "order": 9}
        m = Machine(self)
        m.run("deploy", A)
        m.sick = {f"ecr/myllra:{B}"}
        self.assertEqual(m.run("deploy", B), 1)
        self.assertEqual(m.image(), A)
        m.orgs.append(new)
        self.assertEqual(m.run("up", "new-co"), 0)
        self.assertEqual(m.images["myllra-new-co-blue"], f"ecr/myllra:{A}")
        self.assertEqual((m.serving(), m.serving(new), m.outages), (BLUE, "myllra-new-co-blue", []))

    def test_a_deploy_without_organisations_keeps_the_image_for_the_first(self):
        m = Machine(self, orgs=())
        self.assertEqual(m.run("deploy", A), 0)
        self.assertEqual(m.image(), A)


class Main(unittest.TestCase):
    def test_deploy_needs_a_full_sha(self):
        self.assertEqual(h.main(["deploy", "abc"]), 1)

    def test_unknown_command(self):
        self.assertEqual(h.main(["nope"]), 2)


if __name__ == "__main__":
    unittest.main()
