#!/usr/bin/env python3
"""Tests of scripts/build-catalogue-source.py on a repository made up here.

  python3 scripts/test-build-catalogue-source.py

A build an install has to pass through stays published, byte for byte, and
the index lists it under its entry's steps (#557).
"""

from __future__ import annotations

import hashlib
import importlib.util
import pathlib
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("build_catalogue_source", HERE / "build-catalogue-source.py")
builder = importlib.util.module_from_spec(spec)
sys.modules["build_catalogue_source"] = builder
spec.loader.exec_module(builder)


def profile(version: str, upgrade_from: str = "", note: str = "") -> str:
    body = (
        "apiVersion: gentianos.io/v1alpha1\nkind: ComponentProfile\nmetadata:\n  name: notes\n"
        "spec:\n  classes: [app]\n  launch: tile\n  trustTier: experimental\n"
        f'  version: "{version}"\n  requires:\n    platform: ">=0.5"\n'
        "  package:\n    chart:\n      repository: oci://registry.example.com/notes\n"
        f'      name: notes\n      version: "1.0.0"\n'
    )
    if upgrade_from:
        body += f'  upgrade:\n    from: "{upgrade_from}"\n'
    return body + note


class Steps(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = pathlib.Path(self.tmp.name) / "repo"
        self.out = pathlib.Path(self.tmp.name) / "out"
        bundle = self.repo / "profiles" / "notes"
        bundle.mkdir(parents=True)
        (bundle / "profile.yaml").write_text(profile("3.0.0", ">=2.0.0-dev"))
        (bundle / "kustomization.yaml").write_text("resources:\n- profile.yaml\n")
        self.saved, builder.REPO = builder.REPO, self.repo

    def tearDown(self):
        builder.REPO = self.saved
        self.tmp.cleanup()

    def step(self, version: str, body: str, name: str = "notes") -> bytes:
        path = self.repo / "steps" / name / f"{version}.yaml"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(body)
        return path.read_bytes()

    def test_a_step_is_published_byte_for_byte_and_listed(self):
        kept = self.step("2.0.0-dev", profile("2.0.0-dev", note="# as it was published\n"))
        older = self.step("1.0.0", profile("1.0.0"))
        entries, complaints = builder.build(self.out)
        self.assertEqual(complaints, [])
        (entry,) = entries
        self.assertEqual(entry["upgradeFrom"], ">=2.0.0-dev")
        digest = hashlib.sha256(kept).hexdigest()
        self.assertEqual(
            entry["steps"],
            [
                {"version": "1.0.0", "digest": "sha256:" + hashlib.sha256(older).hexdigest(), "platform": ">=0.5"},
                {"version": "2.0.0-dev", "digest": "sha256:" + digest, "platform": ">=0.5"},
            ],
        )
        self.assertEqual((self.out / "profiles" / "notes" / f"{digest}.yaml").read_bytes(), kept)

    def test_a_step_that_is_not_an_older_build_of_its_profile_is_refused(self):
        self.step("3.0.0", profile("3.0.0"))
        self.step("2.0.0", profile("2.0.0").replace("name: notes\nspec", "name: other\nspec"))
        self.step("1.0.0", profile("1.1.0"))
        _, complaints = builder.build(self.out)
        self.assertEqual(len(complaints), 3, complaints)
        self.assertTrue(any("not older than the current build" in c for c in complaints))
        self.assertTrue(any("is not a build of notes" in c for c in complaints))
        self.assertTrue(any("name the file after it" in c for c in complaints))

    def test_steps_of_a_profile_the_catalog_does_not_publish_are_refused(self):
        self.step("1.0.0", profile("1.0.0"), name="gone")
        _, complaints = builder.build(self.out)
        self.assertEqual(len(complaints), 1, complaints)
        self.assertIn("steps of gone", complaints[0])

    def test_versions_are_in_semantic_version_order(self):
        ordered = ["0.5.9", "0.5.17-dev", "0.5.17-dev.2", "0.5.17-rc.1", "0.5.17", "0.5.18-dev", "1.0.0"]
        self.assertEqual(sorted(reversed(ordered), key=builder.version_key), ordered)
        with self.assertRaises(ValueError):
            builder.version_key("0.5")


if __name__ == "__main__":
    unittest.main()
