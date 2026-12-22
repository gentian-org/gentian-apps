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
from unittest import mock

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


class Survey(unittest.TestCase):
    """What is due is asked from the oldest release on, so that a pin younger
    than the age filter does not leave the source without any release
    (#579); what is found below the pin is not due."""

    def survey(self, found_due):
        young = {"family": "a", "name": "young", "repository": "o/young", "source": "github-releases"}
        older = {"family": "b", "name": "older", "repository": "o/older", "source": "github-releases"}
        series = {"family": "c", "name": "series", "repository": "o/series", "source": "github-releases", "series": "4.x"}
        pins = {"young": "0.26.0", "older": "2.0.0", "series": "4.9.0"}
        asked = {}

        def render(chosen, out, exact=None, **kw):
            if kw.get("min_age"):
                asked.update(exact or {})

        def run(command, config):
            if config.name == "newest":
                return 0, {}
            return 0, {upstream.pipeline_name(e): {"version": v, "ok": True}
                       for e, v in zip((young, older, series), found_due)}

        with (
            mock.patch.object(upstream, "render", render),
            mock.patch.object(upstream, "run", run),
            mock.patch.object(upstream, "pinned", lambda e: {"core": pins[e["name"]], "checksum": ""}),
            mock.patch.object(upstream, "lockstep", lambda chosen: []),
        ):
            rows = {r["entry"]["name"]: r for r in upstream.survey([young, older, series], "7d")}
        return asked, rows

    def test_the_due_run_is_not_bounded_by_the_pin(self):
        asked, _ = self.survey(("0.25.0", "2.1.0", "4.8.0"))
        self.assertEqual(set(asked.values()), {">=0.0.0", "4.x"})

    def test_a_release_below_the_pin_is_not_due(self):
        _, rows = self.survey(("0.25.0", "2.1.0", "4.8.0"))
        self.assertEqual(rows["young"]["due"], "")
        self.assertFalse(upstream.is_due(rows["young"]))
        self.assertTrue(upstream.is_due(rows["older"]))
        # A series keeps what it found below the pin, as it did before.
        self.assertEqual(rows["series"]["due"], "4.8.0")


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


class Maven(unittest.TestCase):
    def doc(self, raw):
        return {"metadata": {"annotations": {upstream.MAVEN_ANNOTATION: raw}}}

    def test_the_annotation_lists_entries_of_source_maven(self):
        raw = "- name: oidc\n  asset: org.example:oidc\n  source: helm\n"
        self.assertEqual(
            upstream.maven_entries(self.doc(raw)), [{"name": "oidc", "asset": "org.example:oidc", "source": "maven"}]
        )

    def test_no_annotation_names_none(self):
        self.assertEqual(upstream.maven_entries({"metadata": {}}), [])

    def test_an_annotation_that_is_no_list_is_refused(self):
        found = upstream.maven_entries(self.doc("name: oidc"))
        self.assertTrue(found and found[0].get("malformed"))

    def test_an_artifact_is_found_by_group_artifact_and_extension(self):
        base = "https://repo.example/releases/"
        self.assertEqual(
            upstream.maven_artifact(base, "org.xwiki.platform:flavor-xip:xip"),
            ("https://repo.example/releases/org/xwiki/platform/flavor-xip", "flavor-xip", "xip"),
        )
        self.assertEqual(upstream.maven_artifact(base, "org.example:oidc")[2], "jar")

    def test_patterns(self):
        self.assertTrue(upstream.matches("2.32.0", ">=2.29.1"))
        self.assertFalse(upstream.matches("2.28.0", ">=2.29.1"))
        self.assertTrue(upstream.matches("2.32.0", "2.x"))
        self.assertTrue(upstream.matches("2.29.1", "2.29.1"))


if __name__ == "__main__":
    unittest.main()
