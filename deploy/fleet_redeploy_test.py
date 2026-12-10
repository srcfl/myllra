"""python3 -m unittest deploy/fleet_redeploy_test.py"""

import importlib.util
import io
import os
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

spec = importlib.util.spec_from_file_location("fleet", Path(__file__).with_name("fleet_redeploy.py"))
fleet = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fleet)


class Fleet(unittest.TestCase):
    def test_urls_by_line_or_comma_without_blanks_or_repeats(self):
        self.assertEqual(fleet.parse_urls("https://a.example/x\n\n https://b.example/y/ ,https://a.example/x"),
                         ["https://a.example/x", "https://b.example/y"])
        self.assertEqual(fleet.parse_urls(""), [])

    def test_an_entry_that_is_not_https_is_refused_without_repeating_it(self):
        with self.assertRaises(ValueError) as e:
            fleet.parse_urls("http://secret.example/x")
        self.assertNotIn("secret", str(e.exception))

    def run_main(self, states):
        out = io.StringIO()
        env = {"LAUNCHER_FLEET_DEPLOY_URLS": "https://one.secret.example/a\nhttps://two.secret.example/b"}
        with mock.patch.dict(os.environ, env), mock.patch.object(fleet, "redeploy", side_effect=states), redirect_stdout(out):
            code = fleet.main()
        return code, out.getvalue()

    def test_all_ready(self):
        code, out = self.run_main(["ready", "ready"])
        self.assertEqual(code, 0)
        self.assertIn("redeployed and ready", out)

    def test_a_failed_build_stops_the_rest_and_the_log_never_names_an_address(self):
        code, out = self.run_main(["failed", "ready"])
        self.assertEqual(code, 1)
        self.assertIn("the rest were not redeployed", out)
        self.assertNotIn("2", out)
        for line in out.splitlines():
            if not line.startswith("::add-mask::"):
                self.assertNotIn("secret.example", line)

    def test_an_error_is_named_by_type_only(self):
        code, out = self.run_main([RuntimeError("https://one.secret.example/a said no"), "ready"])
        self.assertEqual(code, 1)
        self.assertIn("error (RuntimeError)", out)

    def test_no_secret_is_no_work(self):
        with mock.patch.dict(os.environ, {"LAUNCHER_FLEET_DEPLOY_URLS": ""}), redirect_stdout(io.StringIO()):
            self.assertEqual(fleet.main(), 0)


if __name__ == "__main__":
    unittest.main()
