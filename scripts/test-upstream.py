#!/usr/bin/env python3
"""Tests of scripts/upstream.py that need no network and no updatecli.

  python3 scripts/test-upstream.py

An app of a server (Nextcloud's, staged in its image) moves only to a release
that runs on the server as the run leaves it (#546).
"""

from __future__ import annotations

import datetime
import importlib.util
import pathlib
import sys
import unittest

HERE = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("upstream", HERE / "upstream.py")
upstream = importlib.util.module_from_spec(spec)
sys.modules["upstream"] = upstream
spec.loader.exec_module(upstream)

NOW = datetime.datetime(2026, 12, 21, tzinfo=datetime.timezone.utc)
OLD = "2026-11-01T00:00:00Z"
NEW = "2026-12-19T00:00:00Z"
FILE = "images/nextcloud/versions.env"

# What the app store says runs on each server version.
STORE = {
    "33.0.12": {
        "calendar": [{"version": "6.5.0", "created": OLD}],
        "deck": [{"version": "1.17.4", "created": OLD}],
        "spreed": [{"version": "23.0.16", "created": OLD}],
    },
    "34.0.7": {
        "calendar": [{"version": "6.7.1", "created": OLD}, {"version": "6.5.0", "created": OLD}],
        "deck": [
            {"version": "1.18.7", "created": NEW},
            {"version": "1.18.6", "created": OLD},
            {"version": "1.18.0-beta.3", "created": OLD},
        ],
        "spreed": [{"version": "24.0.11", "created": OLD}],
    },
}


def lookup(version, cache):
    return STORE[version]


def row(name, repository, source, pinned, due, series=None, hold=None):
    entry = {"name": name, "repository": repository, "source": source, "versionFile": FILE, "series": series}
    if hold:
        entry["hold"] = hold
    return {"entry": entry, "pinned": pinned, "due": due, "newest": due, "error": "", "moved": False, "waits": ""}


def server(pinned, due):
    return row("nextcloud", upstream.NEXTCLOUD, "oci", pinned, due, series="34.x")


def app(name, pinned, due, series):
    return row(f"nextcloud-{name}", f"nextcloud-releases/{name}", "github-releases", pinned, due, series)


class KeepToServer(unittest.TestCase):
    def test_a_release_the_server_cannot_run_is_not_taken(self):
        rows = [server("33.0.12", ""), app("calendar", "6.5.0", "6.7.1", "6.x")]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertFalse(upstream.is_due(rows[1]))
        self.assertEqual(rows[1]["server"], "Nextcloud 33.0.12")

    def test_apps_follow_the_server_as_the_run_leaves_it(self):
        rows = [server("33.0.12", "34.0.7"), app("calendar", "6.5.0", "6.7.1", "6.x")]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertEqual(rows[1]["due"], "6.7.1")

    def test_a_pinned_release_the_server_no_longer_runs_steps_down(self):
        rows = [server("34.0.7", ""), app("deck", "1.19.3", "", "1.x")]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertEqual(rows[1]["due"], "1.18.7")

    def test_the_newest_that_runs_is_old_enough_and_no_prerelease(self):
        rows = [server("34.0.7", ""), app("deck", "1.19.3", "", "1.x")]
        upstream.keep_to_server(rows, "7d", lookup=lookup, now=NOW)
        self.assertEqual(rows[1]["due"], "1.18.6")

    def test_an_older_due_release_that_runs_stays(self):
        rows = [server("34.0.7", ""), app("calendar", "6.4.0", "6.5.0", "6.x")]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertEqual(rows[1]["due"], "6.5.0")

    def test_no_release_in_the_series_runs_and_the_app_waits(self):
        rows = [server("34.0.7", ""), app("spreed", "23.0.16", "23.0.16", "23.x")]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertFalse(upstream.is_due(rows[1]))
        self.assertIn("23.x", rows[1]["waits"])

    def test_a_held_server_keeps_its_pin_and_a_held_app_is_left(self):
        rows = [
            row("nextcloud", upstream.NEXTCLOUD, "oci", "33.0.12", "34.0.7", "34.x", hold={"reason": "waiting here"}),
            app("calendar", "6.5.0", "6.7.1", "6.x"),
        ]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertFalse(upstream.is_due(rows[1]))

    def test_entries_of_other_version_files_are_left(self):
        other = app("calendar", "6.5.0", "6.7.1", "6.x")
        other["entry"]["versionFile"] = "images/other/versions.env"
        rows = [server("33.0.12", ""), other]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertEqual(other["due"], "6.7.1")

    def test_the_store_not_read_holds_the_apps(self):
        def broken(version, cache):
            raise OSError("down")

        rows = [server("33.0.12", ""), app("calendar", "6.5.0", "6.7.1", "6.x")]
        upstream.keep_to_server(rows, None, lookup=broken, now=NOW)
        self.assertFalse(upstream.is_due(rows[1]))
        self.assertIn("not read", rows[1]["waits"])


class IsDue(unittest.TestCase):
    def test_an_older_release_old_enough_is_not_due(self):
        r = app("collectives", "4.9.0", "4.8.0", "4.x")
        self.assertFalse(upstream.is_due(r))

    def test_an_older_release_is_due_where_the_pinned_one_does_not_run(self):
        rows = [server("34.0.7", ""), app("deck", "1.19.3", "", "1.x")]
        upstream.keep_to_server(rows, None, lookup=lookup, now=NOW)
        self.assertTrue(upstream.is_due(rows[1]))

    def test_a_newer_release_is_due(self):
        self.assertTrue(upstream.is_due(app("calendar", "6.5.0", "6.7.1", "6.x")))


class Pieces(unittest.TestCase):
    def test_series(self):
        self.assertTrue(upstream.in_series("6.7.1", "6.x"))
        self.assertFalse(upstream.in_series("7.0.0", "6.x"))
        self.assertTrue(upstream.in_series("0.20.3", "0.20.x"))
        self.assertFalse(upstream.in_series("0.21.0", "0.20.x"))
        self.assertTrue(upstream.in_series("1.2.3", None))

    def test_age(self):
        self.assertTrue(upstream.old_enough(OLD, "7d", NOW))
        self.assertFalse(upstream.old_enough(NEW, "7d", NOW))
        self.assertTrue(upstream.old_enough(NEW, "12h", NOW))
        self.assertTrue(upstream.old_enough(NEW, None, NOW))


if __name__ == "__main__":
    unittest.main()
