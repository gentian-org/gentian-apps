#!/usr/bin/env python3
"""Upstream Helm charts, mirrored into oci://ghcr.io/gentian-org/charts (#565).

A profile installs an upstream chart from our registry, never from its
publisher's: what a cluster installs is then what was checked here, and the
publisher's repository can go away, move or change a version in place
without a cluster noticing.

Each mirrored chart has charts/<name>/UPSTREAM, an env file:

  CHART_REPOSITORY   the publisher's Helm repository (its index.yaml)
  CHART_NAME         the chart's name there, and here
  CHART_VERSION      the version mirrored
  CHART_SHA256       the SHA-256 of the chart's .tgz

and, where the publisher signs its charts (a .prov file beside the .tgz),
charts/<name>/upstream-key.asc, the publisher's public key.

For every pin this script downloads the .tgz the index lists for the version
and checks it: its SHA-256 is CHART_SHA256, the index's own digest, where it
lists one, agrees, the chart inside is the name and version pinned, and with
a key the .prov is signed by it (helm verify). Anything else fails.

  --publish   also push each chart the registry does not hold yet, as it was
              downloaded, under upstream's name and version, and sign it with
              cosign under the workflow's identity, as the images are. A
              version the registry holds is never pushed again. Apps CI
              publishes from main and develop alike: the bytes are
              upstream's, whichever branch pushes them.

Needs helm, and gpg for a key; --publish also cosign, and helm signed in to
the registry.
"""

from __future__ import annotations

import argparse
import hashlib
import pathlib
import re
import subprocess
import sys
import tempfile
import time
import urllib.parse
import urllib.request

import yaml

from _artefacts import FOUND, MISSING, oci_chart

REPO = pathlib.Path(__file__).resolve().parent.parent
REGISTRY = "oci://ghcr.io/gentian-org/charts"


def pins() -> list[tuple[pathlib.Path, dict[str, str]]]:
    out = []
    for path in sorted(REPO.glob("charts/*/UPSTREAM")):
        values = {}
        for line in path.read_text().splitlines():
            if re.match(r"^[A-Z][A-Z0-9_]*=", line):
                key, value = line.split("=", 1)
                values[key] = value.strip().strip("\"'")
        out.append((path, values))
    return out


def fetch(url: str, to: pathlib.Path | None = None) -> bytes:
    request = urllib.request.Request(url, headers={"User-Agent": "gentian-apps-mirror-charts"})
    with urllib.request.urlopen(request, timeout=120) as answer:
        body = answer.read()
    if to:
        to.write_bytes(body)
    return body


def download(pin: dict[str, str], into: pathlib.Path) -> tuple[pathlib.Path, str, str]:
    """The chart's .tgz, the URL it came from, and the index's digest."""
    base = pin["CHART_REPOSITORY"].rstrip("/") + "/"
    index = yaml.safe_load(fetch(urllib.parse.urljoin(base, "index.yaml"))) or {}
    listed = [e for e in (index.get("entries") or {}).get(pin["CHART_NAME"]) or [] if str(e.get("version")) == pin["CHART_VERSION"]]
    if not listed or not listed[0].get("urls"):
        raise SystemExit(f"{base}index.yaml lists no {pin['CHART_NAME']} {pin['CHART_VERSION']}")
    url = urllib.parse.urljoin(base, listed[0]["urls"][0])
    tgz = into / f"{pin['CHART_NAME']}-{pin['CHART_VERSION']}.tgz"
    fetch(url, tgz)
    return tgz, url, str(listed[0].get("digest") or "")


def check(path: pathlib.Path, pin: dict[str, str], into: pathlib.Path) -> pathlib.Path:
    """Downloads and checks one pinned chart; returns the .tgz."""
    at = path.relative_to(REPO)
    for key in ("CHART_REPOSITORY", "CHART_NAME", "CHART_VERSION", "CHART_SHA256"):
        if not pin.get(key):
            raise SystemExit(f"{at}: {key} is missing")
    if pin["CHART_NAME"] != path.parent.name:
        raise SystemExit(f"{at}: CHART_NAME {pin['CHART_NAME']} is not the directory's name")
    tgz, url, digest = download(pin, into)
    got = hashlib.sha256(tgz.read_bytes()).hexdigest()
    if got != pin["CHART_SHA256"]:
        raise SystemExit(f"{at}: {url} has SHA-256 {got}, not the pinned {pin['CHART_SHA256']}")
    if digest and digest != got:
        raise SystemExit(f"{at}: {url} has SHA-256 {got}, and the index lists {digest}")
    shown = yaml.safe_load(subprocess.run(["helm", "show", "chart", str(tgz)], capture_output=True, text=True, check=True).stdout)
    if (str(shown.get("name")), str(shown.get("version"))) != (pin["CHART_NAME"], pin["CHART_VERSION"]):
        raise SystemExit(f"{at}: {url} holds {shown.get('name')} {shown.get('version')}")
    key = path.parent / "upstream-key.asc"
    signed = ""
    if key.is_file():
        fetch(url + ".prov", pathlib.Path(f"{tgz}.prov"))
        keyring = into / f"{pin['CHART_NAME']}.gpg"
        subprocess.run(["gpg", "--batch", "--yes", "--dearmor", "-o", str(keyring), str(key)], check=True)
        verified = subprocess.run(["helm", "verify", str(tgz), "--keyring", str(keyring)], capture_output=True, text=True, check=False)
        if verified.returncode:
            raise SystemExit(f"{at}: {url}.prov is not signed by {key.relative_to(REPO)}: {verified.stderr.strip()}")
        signed = ", signed by " + next((line.split(":", 1)[1].strip() for line in verified.stdout.splitlines() if line.startswith("Signed by:")), "its publisher")
    print(f"{pin['CHART_NAME']} {pin['CHART_VERSION']}: SHA-256 {got}{', as the index lists' if digest else ''}{signed}")
    return tgz


class PushRefused(Exception):
    pass


def push(tgz: pathlib.Path) -> str:
    """Push a chart and return the manifest digest Helm names.

    The first push into a package the registry does not hold yet can be
    refused after the manifest is stored, before it is tagged; a later
    push tags it. So a refused push is tried again, and Helm's own words
    are shown when it is refused for good.
    """
    said = ""
    for wait in (0, 15, 45):
        time.sleep(wait)
        pushed = subprocess.run(["helm", "push", str(tgz), REGISTRY], capture_output=True, text=True, check=False)
        said = (pushed.stdout + pushed.stderr).strip()
        digest = re.search(r"sha256:[0-9a-f]{64}", pushed.stdout)
        if pushed.returncode == 0 and digest:
            return digest.group()
        print(f"{tgz.name}: helm push refused ({said or 'no output'})", file=sys.stderr)
    raise PushRefused(said or "no output")


def publish(pin: dict[str, str], tgz: pathlib.Path) -> None:
    name, version = pin["CHART_NAME"], pin["CHART_VERSION"]
    held = oci_chart(REGISTRY, name, version, owned=True)
    if held.state == FOUND:
        print(f"{name} {version}: already in {REGISTRY}")
        return
    if held.state != MISSING:
        raise PushRefused(f"whether {REGISTRY} holds it could not be asked: {held.detail}")
    ref = f"{REGISTRY[len('oci://'):]}/{name}@{push(tgz)}"
    # The legacy signature form, as for the images (.github/actions/image).
    signed = subprocess.run(["cosign", "sign", "--yes", "--new-bundle-format=false", "--use-signing-config=false", ref],
                            capture_output=True, text=True, check=False)
    if signed.returncode:
        raise PushRefused(f"pushed as {ref}, but cosign did not sign it: {(signed.stdout + signed.stderr).strip()}")
    print(f"{name} {version}: pushed and signed, {ref}")


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--publish", action="store_true", help="push and sign what the registry does not hold yet")
    args = ap.parse_args()
    found = pins()
    refused = []
    with tempfile.TemporaryDirectory() as tmp:
        for path, pin in found:
            tgz = check(path, pin, pathlib.Path(tmp))
            if args.publish:
                try:
                    publish(pin, tgz)
                except PushRefused as e:
                    refused.append(f"{pin['CHART_NAME']} {pin['CHART_VERSION']}: {e}")
    if refused:
        print("not published:\n  " + "\n  ".join(refused), file=sys.stderr)
        return 1
    print(f"{len(found)} upstream chart(s) checked" + (", the registry holds each" if args.publish else ""))
    return 0


if __name__ == "__main__":
    sys.exit(main())
