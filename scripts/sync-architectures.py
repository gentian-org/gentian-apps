#!/usr/bin/env python3
"""Work out which CPU architectures each app has images for.

    sync-architectures.py            write scripts/data/architectures.yaml
    sync-architectures.py --check    say where that file is wrong

A cluster refuses an app with no image for one of its nodes' architectures
(gentian-os docs/guides/custom-catalogs.md §2): otherwise an amd64-only app
installs on an arm64 node and never starts. It reads that from the catalog
index's ``architectures``, which build-catalogue-source.py takes from the file
this script writes.

The file is in the tree, not worked out while the catalog is built, because
the released catalog has to build to the same bytes on every push until main
moves; a build that asked the registries would change whenever an image
gained a platform.

What an app runs is every container image its charts render with the
profile's values (``helm template``), so a part the profile switches off adds
nothing, plus every image elsewhere in its spec (hooks, provisioning Jobs). A
chart helm cannot render leaves the app unknown.

An image built here (ghcr.io/gentian-org/<name>) has the architectures of its
build job's ``platforms`` in .github/workflows/apps-ci.yaml, amd64 where it
names none; so a release that adds a platform is right at once, before the
registry has it. Any other image has the architectures its registry's manifest
lists.

An app is built for the architectures ALL its images share. An app with an
image whose architectures cannot be read is left out of the file: unknown,
which a cluster installs anywhere. Better that than a guess that refuses an
app which runs.

--check recomputes and fails where the file says an architecture an image
does not have, or is missing one that every image has. An answer that needed a
registry it could not reach is a warning, not a failure (VALIDATE_OFFLINE=1
skips the network and checks nothing but what is built here).
"""

from __future__ import annotations

import argparse
import importlib.util
import json
import re
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

sys.path.insert(0, str(Path(__file__).resolve().parent))
from _artefacts import _MANIFEST_ACCEPT, OFFLINE, _registry_get, _Transient, chart_uses, parse_image  # noqa: E402

REPO = Path(__file__).resolve().parent.parent
DATA = REPO / "scripts" / "data" / "architectures.yaml"
WORKFLOW = REPO / ".github" / "workflows" / "apps-ci.yaml"
OWN = "ghcr.io/gentian-org/"

_spec = importlib.util.spec_from_file_location("validate_image_tags", REPO / "scripts" / "validate-image-tags.py")
_vit = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(_vit)


def built_platforms() -> dict[str, list[str]]:
    """<name> -> the architectures its build job in apps-ci.yaml builds."""
    out: dict[str, list[str]] = {}
    jobs = re.split(r"(?m)^  (?=[a-z0-9-]+:\s*$)", WORKFLOW.read_text())
    for job in jobs:
        if "./.github/actions/image" not in job:
            continue
        m = re.search(r"(?m)^\s+platforms:\s*(\S+)\s*$", job)
        archs = sorted({p.split("/")[1] for p in m.group(1).split(",")}) if m else ["amd64"]
        for name in re.findall(r"\$\{\{\s*env\.IMAGE_ORG\s*\}\}/([a-z0-9][a-z0-9._/-]*):", job):
            out[name] = archs
    return out


def registry_architectures(ref_text: str) -> list[str] | None:
    """The architectures the registry lists for an image, or None."""
    if OFFLINE:
        return None
    # name:tag@digest is pulled by its digest; the tag is a comment.
    if "@" in ref_text:
        name, digest = ref_text.split("@", 1)
        if name.rfind(":") > name.rfind("/"):
            name = name[: name.rfind(":")]
        ref_text = f"{name}@{digest}"
    ref = parse_image(ref_text)
    if ref is None:
        return None
    try:
        status, _, body = _registry_get(ref, f"manifests/{ref.reference}", method="GET", accept=_MANIFEST_ACCEPT)
        if status != 200:
            return None
        manifest = json.loads(body or b"{}")
        if "manifests" in manifest:
            archs = {
                (m.get("platform") or {}).get("architecture")
                for m in manifest["manifests"]
                if (m.get("platform") or {}).get("architecture") not in (None, "unknown")
            }
            return sorted(archs) or None
        digest = (manifest.get("config") or {}).get("digest")
        if not digest:
            return None
        status, _, body = _registry_get(ref, f"blobs/{digest}", method="GET", accept="application/json")
        if status != 200:
            return None
        arch = json.loads(body or b"{}").get("architecture")
        return [arch] if arch else None
    except (_Transient, ValueError):
        return None


def rendered_images(chart: dict, extra: dict) -> list[str] | None:
    """The images of every container the chart renders with the profile's
    values, or None if helm cannot render it."""
    repo = str(chart.get("repository") or "").rstrip("/")
    name = str(chart.get("name") or "")
    version = str(chart.get("version") or "")
    local = _local_chart_dir(name) if repo == "oci://ghcr.io/gentian-org/charts" else None
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
        yaml.safe_dump(extra or {}, f)
    if local is not None:
        source = [str(local)]
    elif repo.startswith("oci://"):
        source = [f"{repo}/{name}"] + (["--version", version] if version else [])
    else:
        source = [name, "--repo", repo] + (["--version", version] if version else [])
    try:
        run = subprocess.run(
            ["helm", "template", "architectures", *source, "-f", f.name],
            capture_output=True, text=True, timeout=300,
        )
    except (OSError, subprocess.TimeoutExpired):
        return None
    finally:
        Path(f.name).unlink(missing_ok=True)
    if run.returncode != 0:
        return None
    images: set[str] = set()

    def walk(node):
        if isinstance(node, dict):
            for key in ("containers", "initContainers", "ephemeralContainers"):
                for c in node.get(key) or []:
                    if isinstance(c, dict) and isinstance(c.get("image"), str):
                        images.add(c["image"])
            for value in node.values():
                walk(value)
        elif isinstance(node, list):
            for value in node:
                walk(value)

    try:
        for doc in yaml.safe_load_all(run.stdout):
            walk(doc)
    except yaml.YAMLError:
        return None
    return sorted(images)


def _local_chart_dir(name: str) -> Path | None:
    """A chart of this repository by its name, rendered from the tree (its
    dependencies must be built: helm dependency build)."""
    for pattern in ("charts/*/Chart.yaml", "images/*/chart/Chart.yaml", "apps/*/chart/Chart.yaml"):
        for path in REPO.glob(pattern):
            if (yaml.safe_load(path.read_text()) or {}).get("name") == name:
                return path.parent
    return None


def app_images(spec: dict) -> tuple[list[str], bool]:
    """The images an app runs, and whether one of its charts could not be
    rendered (then they are not all known)."""
    refs: list[str] = []
    for _, chart, extra in chart_uses(spec):
        images = rendered_images(chart, extra)
        if images is None:
            return [], True
        refs += images
    # Images outside the charts: hooks, provisioning Jobs.
    rest = {k: v for k, v in spec.items() if k not in ("package", "extensions")}
    refs += [ref for _, ref in _vit.other_images(rest, ["spec"])]
    return sorted(set(refs)), False


def architectures_of(spec: dict, built: dict[str, list[str]], why: list[str]) -> list[str] | None:
    """The architectures every image of the app has, or None (unknown)."""
    refs, unnamed = app_images(spec)
    if unnamed:
        why.append("a chart could not be rendered")
        return None
    if not refs:
        why.append("no image found")
        return None
    common: set[str] | None = None
    for ref in refs:
        if ref.startswith(OWN):
            name = ref[len(OWN) :].split("@")[0].rsplit(":", 1)[0]
            archs = built.get(name) or registry_architectures(ref)
        else:
            archs = registry_architectures(ref)
        if not archs:
            why.append(f"{ref}: its architectures could not be read")
            return None
        common = set(archs) if common is None else common & set(archs)
    return sorted(common or [])


def profiles() -> list[tuple[str, dict]]:
    out = []
    for path in sorted(REPO.glob("profiles/**/profile.yaml")):
        doc = yaml.safe_load(path.read_text()) or {}
        name = (doc.get("metadata") or {}).get("name")
        if doc.get("kind") == "ComponentProfile" and name:
            out.append((name, doc.get("spec") or {}))
    return out


def compute() -> tuple[dict[str, list[str]], dict[str, list[str]]]:
    built = built_platforms()
    known, unknown = {}, {}
    for name, spec in profiles():
        why: list[str] = []
        archs = architectures_of(spec, built, why)
        if archs is None:
            unknown[name] = why
        else:
            known[name] = archs
    return known, unknown


def read() -> dict[str, list[str]]:
    return (yaml.safe_load(DATA.read_text()) or {}).get("architectures") or {} if DATA.exists() else {}


def write(known: dict[str, list[str]]) -> None:
    DATA.write_text(
        "# Generated by scripts/sync-architectures.py. Do not edit; run it again.\n"
        "# The CPU architectures every image of each app has. An app not listed is unknown.\n"
        + yaml.safe_dump({"architectures": dict(sorted(known.items()))}, sort_keys=False, default_flow_style=None)
    )


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--check", action="store_true", help="compare the file with what the images say")
    args = ap.parse_args()
    known, unknown = compute()
    if not args.check:
        write(known)
        print(f"{len(known)} app(s) with known architectures written to {DATA.relative_to(REPO)}; {len(unknown)} unknown")
        for name, why in sorted(unknown.items()):
            print(f"  unknown {name}: {'; '.join(why)}")
        return 0
    stated = read()
    errors = []
    for name, archs in sorted(stated.items()):
        if name in unknown:
            print(f"warning: {name}: cannot be checked now ({'; '.join(unknown[name])})", file=sys.stderr)
        elif name not in known:
            errors.append(f"{name}: listed, but there is no such app")
        elif sorted(archs) != known[name]:
            errors.append(f"{name}: the file says {archs}, its images have {known[name]}")
    for name, archs in sorted(known.items()):
        if name not in stated:
            errors.append(f"{name}: not listed, its images have {archs}")
    for e in errors:
        print(f"error: {e}", file=sys.stderr)
    if errors:
        print("Run scripts/sync-architectures.py and commit scripts/data/architectures.yaml.", file=sys.stderr)
        return 1
    print(f"{len(stated)} app(s) checked against their images")
    return 0


if __name__ == "__main__":
    sys.exit(main())
