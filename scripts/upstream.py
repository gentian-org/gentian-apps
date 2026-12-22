#!/usr/bin/env python3
"""Upstream releases, read from each profile's spec.upstream (gentian-os#1881).

A profile names the sources its app is built from, where the catalog pins
each version (one place, gentian-apps#448), and how a new release is verified.
Every entry is three independent answers, and this script has one small piece
per answer, so a new channel is one new piece and not a new code path per app:

  source      where releases are listed    github-releases, github-tags, oci,
                                           helm (a chart mirrored here),
                                           maven (an artifact in a Maven
                                           repository; see below)
  pin         where the catalog writes it  KEY in an env file, a path in a
                                           YAML file; a plain version, a tag,
                                           or an image reference tag@digest
  checksum    how a release is verified    upstream-checksum-file,
                                           sha256-of-asset, commit, digest

updatecli finds the releases, filters them by age and version and writes the
pins; it is found on PATH, or at $UPDATECLI. What follows from a moved pin is
the catalog's own rule and is done here: IMAGE_TAG, and the patch version of
every chart whose image or values changed.

  check            every entry is well formed, its pin exists and is a
                   version, and its checksum is pinned. Run by CI; no network.
  report           per source: the version pinned, the newest release, the
                   newest one old enough to adopt, whether it is held, and
                   whether upstream moved the pinned tag (its checksum no
                   longer matches). Written to the dashboard issue "Upstream"
                   (--issue), or printed.
  apply            writes every update that is due into the working tree and
                   stops: for a person who wants to look or build first.
  pull-request     apply, then one pull request into develop from the branch
                   upstream/updates. A release counts only once it is
                   --min-age old (7d); --any-age drops that for a run a person
                   starts. An update that breaks by the source's scheme (a new
                   major; with semver-0 also a new 0.x minor) is named in the
                   title.
  security         every HIGH and CRITICAL finding in what is pinned:
                   images scanned with Trivy (on PATH, or at $TRIVY),
                   GitHub sources matched against their repository's
                   advisories. Whether upstream's newest release in the
                   series is without it, or a rebuild of the pinned image.
                   --sarif FILE writes the findings for GitHub's code
                   scanning; --apply writes the releases that fix one, of any
                   age; --pull-request also opens their pull request from the
                   branch upstream/security.
  builds           --commit SHA: points every profile that names a chart
                   SHA changed, or an image built from a versions.env it
                   changed, at SHA's develop builds (<version>-develop.<sha7>,
                   develop-<sha7>), once the registry holds them; a profile on
                   the build of a later commit stays. Prints what it would do;
                   --apply writes it, --pull-request opens it from the branch
                   upstream/builds.
  verify           prints the checksum of one release (used by the manifests).

A profile may also name the release line it is on, where upstream starts a
line as a branch and tags nothing (Odoo: OCA/OCB's 19.0, 20.0):

  gentianos.io/upstream-line: OCA/OCB@19.0

report shows a newer line of that repository as breaking. Nothing moves to it
here: a new line is a migration a person does.

Every profile names its sources, or says why it has none, so that nothing
falls behind unseen: check refuses a profile with neither.

  gentianos.io/upstream-none: modules of Odoo itself, which odoo-base-ce runs

The platform's schema has no Maven source, so a profile names its Maven
artifacts in an annotation instead: a YAML list of entries shaped like
spec.upstream's, with source maven implied, repository the Maven
repository's https:// URL and asset groupId:artifactId[:extension] (jar by
default). They are followed like every other entry, verified by the SHA-1
the repository publishes beside the artifact, and pinned as SHA-256.

  gentianos.io/upstream-maven: |
    - name: oidc-authenticator
      repository: https://nexus.xwiki.org/nexus/content/repositories/releases
      asset: org.xwiki.contrib.oidc:oidc-authenticator
      versionFile: images/xwiki/versions.env
      key: OIDC_VERSION
      checksum: sha256-of-asset
      checksumKey: OIDC_SHA256
      maintainer: brandli

  --apps a,b       only the profiles of these families (wordcraft, nextcloud).
  --root DIR       the catalog's checkout; this script's own by default.

GITHUB_TOKEN is read for GitHub's API; pull-request also needs git and gh
signed in to push the branch and open the pull request, and commits as git's
configured user. Apps CI runs on the pull request only when it is not opened
with a workflow's own token (the workflow uses a GitHub App's).
"""

from __future__ import annotations

import argparse
import datetime
import email.utils
import hashlib
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from xml.etree import ElementTree

import yaml

REPO = pathlib.Path(__file__).resolve().parent.parent
PIPELINE = "upstream"
LABEL = "upstream-update"
BRANCH = "upstream/updates"
ISSUE_TITLE = "Upstream"
REPORTS = pathlib.Path("/tmp/updatecli/report")
NAME = re.compile(r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
SERIES = re.compile(r"^(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))?\.x$")
# A tag as upstreams write them: v20.1.0, 1.7.7-apache-nonroot, 0.10.2-slim.
# What is around the three numbers is the tag's flavor, and an update keeps it.
TAG = re.compile(r"^(?P<prefix>v?)(?P<core>\d+\.\d+\.\d+)(?P<suffix>(?:[-+.][0-9A-Za-z.+-]+)?)$")
IMAGE_REF = re.compile(r"^(?P<repo>[^@\s]+/[^@:\s]+):(?P<tag>[^@:/\s]+)(?:@(?P<digest>sha256:[0-9a-f]{64}))?$")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
LINE_ANNOTATION = "gentianos.io/upstream-line"
NONE_ANNOTATION = "gentianos.io/upstream-none"
MAVEN_ANNOTATION = "gentianos.io/upstream-maven"
LINE = re.compile(r"^(?P<repo>[^/\s@]+/[^/\s@]+)@(?P<line>\d+(?:\.\d+)*)$")
HEX = {"sha256-of-asset": 64, "upstream-checksum-file": 64, "commit": 40}
KINDS = {"github-releases", "github-tags", "oci", "helm", "maven"}
CHECKSUMS = {"sha256-of-asset", "upstream-checksum-file", "cosign", "digest", "commit"}
# The combinations of source and checksum this script can follow.
HANDLED = {
    ("github-releases", "upstream-checksum-file"),
    ("github-releases", "sha256-of-asset"),
    ("github-releases", "commit"),
    ("github-tags", "commit"),
    ("oci", "digest"),
    ("helm", "sha256-of-asset"),
    ("maven", "sha256-of-asset"),
}


# ── Pins: where the catalog writes a version ───────────────────────────────


def read_pin(file: pathlib.Path, key: str) -> str | None:
    """The value at key: a variable of an env file, a dotted path in YAML."""
    if file.suffix in (".yaml", ".yml"):
        node = yaml.safe_load(file.read_text())
        for part in key.split("."):
            if not isinstance(node, dict) or part not in node:
                return None
            node = node[part]
        return None if isinstance(node, (dict, list)) or node is None else str(node)
    for line in file.read_text().splitlines():
        if line.startswith(f"{key}="):
            return line.split("=", 1)[1].strip().strip("\"'")
    return None


def write_env(file: pathlib.Path, key: str, value: str) -> None:
    text = file.read_text()
    file.write_text(re.sub(rf"(?m)^{re.escape(key)}=.*$", f"{key}={value}", text, count=1))


def pinned(entry: dict) -> dict:
    """What the catalog pins for an entry: the tag, its three parts, the
    checksum, and whether the pin is a whole image reference or a tag with
    its digest (tag@sha256:..., for a chart that takes no digest of its own)."""
    file = REPO / entry["versionFile"]
    raw = read_pin(file, entry["key"]) or ""
    ref = IMAGE_REF.match(raw) if entry["source"] == "oci" else None
    inline = None if ref or entry["source"] != "oci" else re.fullmatch(rf"([^@\s]+)@({DIGEST.pattern})", raw)
    tag = ref.group("tag") if ref else inline.group(1) if inline else raw
    parts = TAG.match(tag)
    if ref:
        checksum = ref.group("digest") or ""
    elif inline:
        checksum = inline.group(2)
    elif entry.get("checksumKey"):
        checksum = read_pin(file, entry["checksumKey"]) or ""
    else:
        checksum = ""
    return {
        "raw": raw,
        "reference": ref.group("repo") if ref else "",
        "inline": bool(inline),
        "tag": tag,
        "prefix": parts.group("prefix") if parts else "",
        "core": parts.group("core") if parts else "",
        "suffix": parts.group("suffix") if parts else "",
        "checksum": checksum,
    }


# ── Reading the entries ────────────────────────────────────────────────────


def profiles(apps: set[str] | None = None) -> list[tuple[pathlib.Path, dict, str]]:
    """Every profile, with its family; only those of apps when given."""
    out = []
    for path in sorted(REPO.glob("profiles/**/profile.yaml")):
        doc = yaml.safe_load(path.read_text()) or {}
        family = ((doc.get("metadata") or {}).get("labels") or {}).get("gentianos.io/profile-family") or path.parts[-3]
        if not apps or family in apps:
            out.append((path, doc, family))
    return out


def maven_entries(doc: dict) -> list[dict]:
    """The entries a profile names in gentianos.io/upstream-maven."""
    raw = ((doc.get("metadata") or {}).get("annotations") or {}).get(MAVEN_ANNOTATION)
    if raw is None:
        return []
    listed = yaml.safe_load(str(raw))
    if not isinstance(listed, list) or not all(isinstance(e, dict) for e in listed):
        return [{"source": "maven", "name": "", "malformed": True}]
    return [{**e, "source": "maven"} for e in listed]


def entries(apps: set[str] | None = None) -> list[dict]:
    """Every spec.upstream entry, and every one a profile names in
    gentianos.io/upstream-maven, with the profile it is in and its family."""
    out = []
    for path, doc, family in profiles(apps):
        for entry in [*((doc.get("spec") or {}).get("upstream") or []), *maven_entries(doc)]:
            out.append({**entry, "profile": doc["metadata"]["name"], "family": family, "path": path})
    return out


def release_lines(apps: set[str] | None = None) -> list[dict]:
    """Every profile's gentianos.io/upstream-line: the repository, and the
    line (branch) the profile is on."""
    out = []
    for path, doc, family in profiles(apps):
        raw = ((doc.get("metadata") or {}).get("annotations") or {}).get(LINE_ANNOTATION)
        if raw is None:
            continue
        found = LINE.match(str(raw).strip())
        out.append(
            {
                "raw": str(raw),
                "repository": found.group("repo") if found else "",
                "line": found.group("line") if found else "",
                "profile": doc["metadata"]["name"],
                "family": family,
                "path": path,
            }
        )
    return out


def unfollowed(apps: set[str] | None = None) -> tuple[list[dict], list[str]]:
    """The profiles that say why they have no spec.upstream, with the reason;
    and what is wrong: a profile with neither, a reason too short to judge,
    or a reason beside sources."""
    out, wrong = [], []
    for path, doc, family in profiles(apps):
        at = path.relative_to(REPO)
        has = bool((doc.get("spec") or {}).get("upstream")) or bool(maven_entries(doc))
        reason = str(((doc.get("metadata") or {}).get("annotations") or {}).get(NONE_ANNOTATION) or "").strip()
        if has and reason:
            wrong.append(f"{at}: spec.upstream and {NONE_ANNOTATION} both; keep one")
        elif not has and not reason:
            wrong.append(f"{at}: no spec.upstream; name the sources (§4.8), or say why there are none in {NONE_ANNOTATION}")
        elif not has and len(reason) < 10:
            wrong.append(f"{at}: {NONE_ANNOTATION} says why, in 10 characters or more")
        elif not has:
            out.append({"profile": doc["metadata"]["name"], "family": family, "reason": reason})
    return out, wrong


def line_problems(line: dict) -> list[str]:
    if line["line"]:
        return []
    return [
        f"{line['path'].relative_to(REPO)}: {LINE_ANNOTATION} {line['raw']!r} is not owner/name@line, "
        "such as OCA/OCB@19.0"
    ]


def copy_of(repository: str) -> str:
    """A reference to an image of repository, with its tag and any digest."""
    return rf"{re.escape(repository)}:[\w.-]+(?:@sha256:[0-9a-f]{{64}})?(?![\w.-])"


def values_of(text: str) -> str:
    """A YAML file without its comment lines."""
    return "\n".join("" if line.lstrip().startswith("#") else line for line in text.splitlines())


def problems(entry: dict) -> list[str]:
    """What is wrong with one entry: what the platform's schema refuses, and
    what this script cannot act on."""
    at = f"{entry['path'].relative_to(REPO)}: spec.upstream {entry.get('name')!r}"
    if entry["source"] == "maven":
        at = f"{entry['path'].relative_to(REPO)}: {MAVEN_ANNOTATION} {entry.get('name')!r}"
        if entry.get("malformed"):
            return [f"{at}: is not a YAML list of entries"]
    out = []
    for field in ("name", "source", "repository", "versionFile", "key", "checksum", "maintainer"):
        if not entry.get(field):
            out.append(f"{at}: {field} is required")
    if out:
        return out
    source, checksum = entry["source"], entry["checksum"]
    if not NAME.match(entry["name"]):
        out.append(f"{at}: name is not a DNS label")
    if source not in KINDS:
        out.append(f"{at}: source {source!r} is none of {sorted(KINDS)}")
    if checksum not in CHECKSUMS:
        out.append(f"{at}: checksum {checksum!r} is none of {sorted(CHECKSUMS)}")
    if entry.get("asset") and source not in ("github-releases", "helm", "maven"):
        out.append(
            f"{at}: asset is for source github-releases, the chart's name for helm, "
            "and groupId:artifactId[:extension] for maven"
        )
    if checksum in HEX and not entry.get("checksumKey"):
        out.append(f"{at}: checksum {checksum} needs checksumKey")
    if entry.get("series") and not SERIES.match(str(entry["series"])):
        out.append(f"{at}: series {entry['series']!r} is not like 18.x or 0.20.x")
    if entry.get("scheme", "semver") not in ("semver", "semver-0"):
        out.append(f"{at}: scheme is semver or semver-0")
    if "hold" in entry and len(str((entry.get("hold") or {}).get("reason") or "")) < 10:
        out.append(f"{at}: a hold says why, in reason (10 characters or more)")
    if (source, checksum) not in HANDLED:
        out.append(f"{at}: scripts/upstream.py does not handle source {source} with checksum {checksum} yet")
        return out
    if checksum in ("sha256-of-asset", "upstream-checksum-file"):
        if not entry.get("asset"):
            out.append(f"{at}: checksum {checksum} is of an asset: name it")
    if source.startswith("github-") and not re.match(r"^[^/\s]+/[^/\s]+$", entry["repository"]):
        out.append(f"{at}: repository is owner/name on GitHub")
    if source == "helm" and not entry["repository"].startswith("https://"):
        out.append(f"{at}: repository is the chart repository's https:// URL, the one its index.yaml is at")
    if source == "maven":
        if not entry["repository"].startswith("https://"):
            out.append(f"{at}: repository is the Maven repository's https:// URL")
        if not MAVEN_ASSET.fullmatch(str(entry.get("asset") or "")):
            out.append(f"{at}: asset is groupId:artifactId, or groupId:artifactId:extension")
    file = REPO / entry["versionFile"]
    if not file.is_file():
        out.append(f"{at}: versionFile {entry['versionFile']} does not exist")
        return out
    pin = pinned(entry)
    if not pin["raw"]:
        out.append(f"{at}: {entry['versionFile']} has no {entry['key']}")
        return out
    if not pin["core"]:
        out.append(f"{at}: {entry['key']}={pin['raw']} is not a version (1.2.3, with what the tag adds around it)")
    if source != "oci" and (pin["prefix"] or pin["suffix"]):
        out.append(
            f"{at}: {entry['key']}={pin['raw']} is pinned as the bare version, without {pin['prefix'] or pin['suffix']!r}"
        )
    if pin["reference"] and pin["reference"] != entry["repository"]:
        out.append(f"{at}: {entry['key']} pins {pin['reference']}, not repository {entry['repository']}")
    if file.suffix in (".yaml", ".yml"):
        text = file.read_text()
        for key, current in ((entry["key"], pin["raw"]), (entry.get("checksumKey"), pin["checksum"])):
            if key and current and len(re.findall(yaml_line(key, current), text)) != 1:
                out.append(
                    f"{at}: {entry['versionFile']} needs one line '{key.split('.')[-1]}: {current}', "
                    "which an update rewrites"
                )
    if entry.get("checksumKey") and read_pin(file, entry["checksumKey"]) is None:
        out.append(f"{at}: {entry['versionFile']} has no {entry['checksumKey']}")
    elif checksum == "digest" and not DIGEST.fullmatch(pin["checksum"]):
        out.append(
            f"{at}: checksum digest, and no digest is pinned: write {entry['key']} as tag@sha256:..., "
            "or name the digest's place in checksumKey"
        )
    elif checksum in HEX and not re.fullmatch(rf"[0-9a-f]{{{HEX[checksum]}}}", pin["checksum"]):
        out.append(f"{at}: {entry['checksumKey']} is not a {checksum} ({HEX[checksum]} hex digits)")
    if source == "oci" and pin["core"]:
        # A copy of the image in the profile (a Job that runs it) is the pin,
        # tag and digest, or it drifts from what the chart runs. Comments
        # are not copies.
        want = f"{entry['repository']}:{pin['tag']}@{pin['checksum']}"
        for found in sorted(set(re.findall(copy_of(entry["repository"]), values_of(entry["path"].read_text())))):
            if found != want:
                out.append(f"{at}: the profile runs {found}; a copy of the pinned image is {want}")
    return out


def lockstep(chosen: list[dict]) -> list[list[dict]]:
    """Entries that are one release seen twice, such as an app's source tag
    and its image: the same version file, the same version, and IMAGE_TAG
    starts with it. They move together or not at all."""
    groups: dict[tuple, list[dict]] = {}
    for entry in chosen:
        file = REPO / entry["versionFile"]
        if file.suffix != ".env":
            continue
        core = pinned(entry)["core"]
        image = TAG.match(read_pin(file, "IMAGE_TAG") or "")
        if core and image and image.group("core") == core:
            groups.setdefault((entry["versionFile"], core), []).append(entry)
    return [g for g in groups.values() if len(g) > 1]


# ── Checksums: how a release is verified ───────────────────────────────────


def fetch(url: str):
    return urllib.request.urlopen(urllib.request.Request(url, headers={"User-Agent": "upstream-check"}), timeout=120)


def listed_checksum(base: str, name: str) -> str:
    """The SHA-256 a release's checksum file lists for one asset."""
    for sums in ("SHA256SUMS", "SHA256SUMS.txt"):
        try:
            lines = fetch(f"{base}/{sums}").read().decode().splitlines()
        except urllib.error.HTTPError as err:
            if err.code != 404:
                raise
            continue
        for line in lines:
            fields = line.split()
            if len(fields) == 2 and fields[1].lstrip("*") == name and re.fullmatch(r"[0-9a-f]{64}", fields[0]):
                return fields[0]
        raise SystemExit(f"{base}/{sums} does not list {name}")
    raise urllib.error.HTTPError(base, 404, "no SHA256SUMS or SHA256SUMS.txt", None, None)


def helm_index(repository: str) -> dict:
    with fetch(urllib.parse.urljoin(repository.rstrip("/") + "/", "index.yaml")) as answer:
        return yaml.safe_load(answer) or {}


def helm_newest(repository: str, name: str, pattern: str, min_age: str = "") -> str:
    """The newest stable version of a chart in a Helm repository that is in
    pattern (a series 18.x, >=1.2.3, or one version) and min_age old: what
    updatecli's helmchart source would find, had it an age filter."""
    now = datetime.datetime.now(datetime.timezone.utc)
    fit = []
    for e in (helm_index(repository).get("entries") or {}).get(name) or []:
        version = str(e.get("version") or "")
        if not stable(version) or not old_enough(str(e.get("created") or "1970-01-01T00:00:00Z"), min_age or None, now):
            continue
        if matches(version, pattern):
            fit.append(version)
    if not fit:
        raise SystemExit(f"{repository} has no {name} in {pattern}" + (f" {min_age} old" if min_age else ""))
    return max(fit, key=core_key)


MAVEN_ASSET = re.compile(r"[\w.-]+:[\w.-]+(?::[\w.-]+)?")


def maven_artifact(repository: str, asset: str) -> tuple[str, str, str]:
    """The URL of an artifact's directory, its artifactId and extension."""
    group, artifact, *rest = asset.split(":")
    return f"{repository.rstrip('/')}/{group.replace('.', '/')}/{artifact}", artifact, (rest or ["jar"])[0]


def maven_newest(repository: str, asset: str, pattern: str, min_age: str = "") -> str:
    """The newest stable version of a Maven artifact that is in pattern and
    min_age old. maven-metadata.xml lists versions without dates, so a
    release's age is its .pom's Last-Modified, asked newest first."""
    base, artifact, _ = maven_artifact(repository, asset)
    with fetch(f"{base}/maven-metadata.xml") as answer:
        listed = [v.text.strip() for v in ElementTree.parse(answer).iter("version") if v.text]
    now = datetime.datetime.now(datetime.timezone.utc)
    for version in sorted((v for v in listed if stable(v) and matches(v, pattern)), key=core_key, reverse=True):
        if not min_age:
            return version
        with fetch(f"{base}/{version}/{artifact}-{version}.pom") as answer:
            made = email.utils.parsedate_to_datetime(answer.headers["Last-Modified"])
        if old_enough(made.isoformat(), min_age, now):
            return version
    raise SystemExit(f"{base} has no version in {pattern}" + (f" {min_age} old" if min_age else ""))


def maven_checksum(repository: str, asset: str, version: str) -> str:
    """The SHA-256 of one Maven artifact, once its bytes match the SHA-1 the
    repository publishes beside it."""
    base, artifact, extension = maven_artifact(repository, asset)
    url = f"{base}/{version}/{artifact}-{version}.{extension}"
    with fetch(f"{url}.sha1") as answer:
        published = answer.read().decode().split()[0].lower()
    sha1, sha256 = hashlib.sha1(), hashlib.sha256()
    with fetch(url) as body:
        for block in iter(lambda: body.read(1 << 20), b""):
            sha1.update(block)
            sha256.update(block)
    if sha1.hexdigest() != published:
        raise SystemExit(f"{url} has SHA-1 {sha1.hexdigest()}, and the repository publishes {published}")
    return sha256.hexdigest()


def matches(version: str, pattern: str) -> bool:
    """Whether version is in pattern: a series 18.x, >=1.2.3, or one version."""
    if SERIES.match(pattern):
        return in_series(version, pattern)
    if pattern.startswith(">="):
        return core_key(version) >= core_key(pattern[2:].strip())
    return version == pattern


def verify(kind: str, repository: str, version: str, asset: str = "") -> str:
    """The checksum of one release, read from upstream. A project tags a
    release v1.2.3 or 1.2.3; both are tried. A chart in a Helm repository
    (an https:// repository, asset its name) is the .tgz its index lists; a
    Maven artifact (asset groupId:artifactId[:extension]) the file itself."""
    if repository.startswith("https://") and ":" in asset:
        return maven_checksum(repository, asset, version)
    if repository.startswith("https://"):
        listed = [
            e for e in (helm_index(repository).get("entries") or {}).get(asset) or [] if str(e.get("version")) == version
        ]
        if not listed or not listed[0].get("urls"):
            raise SystemExit(f"{repository} lists no {asset} {version}")
        url = urllib.parse.urljoin(repository.rstrip("/") + "/", listed[0]["urls"][0])
        digest = hashlib.sha256()
        with fetch(url) as body:
            for block in iter(lambda: body.read(1 << 20), b""):
                digest.update(block)
        if listed[0].get("digest") and listed[0]["digest"] != digest.hexdigest():
            raise SystemExit(f"{url} has SHA-256 {digest.hexdigest()}, and the index lists {listed[0]['digest']}")
        return digest.hexdigest()
    tags = [f"v{version}", version]
    if kind == "commit":
        refs = [f"refs/tags/{t}{peel}" for t in tags for peel in ("^{}", "")]
        listed = subprocess.run(
            ["git", "ls-remote", f"https://github.com/{repository}.git", *refs],
            capture_output=True,
            text=True,
            check=True,
        ).stdout
        found = dict(reversed(line.split("\t")) for line in listed.splitlines() if "\t" in line)
        for ref in refs:  # the commit an annotated tag names comes first
            if ref in found:
                return found[ref]
        raise SystemExit(f"{repository} has no tag {' or '.join(tags)}")
    name = asset.replace("{version}", version)
    for tag in tags:
        base = f"https://github.com/{repository}/releases/download/{tag}"
        try:
            if kind == "upstream-checksum-file":
                return listed_checksum(base, name)
            digest = hashlib.sha256()
            with fetch(f"{base}/{name}") as body:
                for block in iter(lambda: body.read(1 << 20), b""):
                    digest.update(block)
            return digest.hexdigest()
        except urllib.error.HTTPError as err:
            if err.code != 404:
                raise
    raise SystemExit(f"{repository} has no release {' or '.join(tags)} with {name}")


def checksum_source(entry: dict, version: str) -> dict:
    """The updatecli source that yields the checksum of one version; version
    is a literal, or the template of the version source."""
    if entry["checksum"] == "digest":
        pin = pinned(entry)
        return {
            "kind": "dockerdigest",
            "spec": {"image": entry["repository"], "tag": f"{pin['prefix']}{version}{pin['suffix']}", "hidetag": True},
            "transformers": [{"trimprefix": "@"}],
        }
    command = [
        sys.executable,
        str(pathlib.Path(__file__).resolve()),
        "verify",
        entry["checksum"],
        entry["repository"],
        version,
        entry.get("asset", ""),
    ]
    return {"kind": "shell", "spec": {"command": " ".join(f'"{c}"' for c in command)}}


# ── Sources: where releases are listed ─────────────────────────────────────


def constraint(entry: dict, pin: dict) -> str:
    """The versions to look at: the series, or anything from the pinned one."""
    if entry.get("series"):
        return str(entry["series"])
    return f">={pin['core']}"


def version_source(entry: dict, pattern: str, min_age: str | None) -> dict:
    """The updatecli source that yields the newest version matching pattern,
    as the bare version: what the tag adds around it is cut off."""
    pin = pinned(entry)
    age = {"age": {"minimum": min_age}} if min_age else {}
    if entry["source"] == "oci":
        flavor = rf"^{re.escape(pin['prefix'])}(\d+\.\d+\.\d+){re.escape(pin['suffix'])}$"
        source = {
            "kind": "dockerimage",
            "spec": {
                "image": entry["repository"],
                "tagfilter": flavor,
                "versionfilter": {"kind": "regex/semver", "regex": flavor, "pattern": pattern},
                **age,
            },
            "transformers": [],
        }
        if pin["prefix"]:
            source["transformers"].append({"trimprefix": pin["prefix"]})
        if pin["suffix"]:
            source["transformers"].append({"trimsuffix": pin["suffix"]})
        return source
    if entry["source"] in ("helm", "maven"):
        command = [
            sys.executable,
            str(pathlib.Path(__file__).resolve()),
            "newest",
            entry["repository"],
            entry["asset"],
            pattern,
            min_age or "",
        ]
        return {"kind": "shell", "spec": {"command": " ".join(f'"{c}"' for c in command)}, "transformers": []}
    if entry["source"] == "github-tags":
        return {
            "kind": "gittag",
            "spec": {
                "url": f"https://github.com/{entry['repository']}.git",
                "versionfilter": {"kind": "semver", "pattern": pattern},
                **age,
            },
            "transformers": [{"trimprefix": "v"}],
        }
    owner, repo = entry["repository"].split("/", 1)
    return {
        "kind": "githubrelease",
        "spec": {
            "owner": owner,
            "repository": repo,
            "token": '{{ requiredEnv "GITHUB_TOKEN" }}',
            "typefilter": {"release": True, "prerelease": False, "draft": False},
            "versionfilter": {"kind": "semver", "pattern": pattern},
            **age,
        },
        "transformers": [{"trimprefix": "v"}],
    }


# ── Manifests ──────────────────────────────────────────────────────────────


def pipeline_name(entry: dict) -> str:
    return f"{entry['family']}: {entry['name']} ({entry['repository']})"


def yaml_line(key: str, current: str) -> str:
    """The one line of a YAML file that holds key's value: its last part,
    then the value as pinned now, quoted or not. A line edit keeps the file's
    comments, indentation and quotes as they are, which rewriting the YAML
    would not."""
    return rf"""(?m)^(\s*{re.escape(key.split(".")[-1])}:\s*)(["']?){re.escape(current)}["']?(\s*(?:#.*)?)$"""


def pin_target(entry: dict, key: str, value: str, current: str) -> dict:
    file = entry["versionFile"]
    if file.endswith((".yaml", ".yml")):
        spec = {
            "file": file,
            "matchpattern": yaml_line(key, current),
            "replacepattern": f"${{1}}${{2}}{value}${{2}}${{3}}",
        }
    else:
        spec = {"file": file, "matchpattern": rf"(?m)^{re.escape(key)}=.*$", "replacepattern": f"{key}={value}"}
    return {"name": f"{file}: {key}", "kind": "file", "disablesourceinput": True, "spec": spec}


def manifest(entry: dict, *, pattern: str | None = None, min_age: str | None = None, write: bool = False) -> dict:
    """One updatecli pipeline for one entry. Without write it only looks: the
    newest version in pattern, its checksum, and the checksum upstream gives
    for the pinned version today."""
    pin = pinned(entry)
    version = version_source(entry, pattern or constraint(entry, pin), min_age)
    version["name"] = f"newest of {entry['repository']}" + (f" at least {min_age} old" if min_age else "")
    if not version["transformers"]:
        del version["transformers"]
    checksum = checksum_source(entry, '{{ source "version" }}')
    checksum.update(name=f"{entry['checksum']} of that version", dependson=["version"])
    doc: dict = {"name": pipeline_name(entry), "pipelineid": PIPELINE, "sources": {"version": version}}
    if not write:
        if min_age:
            return doc
        again = checksum_source(entry, pin["core"])
        again["name"] = f"{entry['checksum']} of the pinned {pin['core']}, as upstream has it now"
        doc["sources"]["pinned"] = again
        return doc
    doc["sources"]["checksum"] = checksum
    tag = f'{pin["prefix"]}{{{{ source "version" }}}}{pin["suffix"]}'
    found = '{{ source "checksum" }}'
    if pin["reference"]:
        doc["targets"] = {"pin": pin_target(entry, entry["key"], f"{pin['reference']}:{tag}@{found}", pin["raw"])}
    elif pin["inline"]:
        doc["targets"] = {"pin": pin_target(entry, entry["key"], f"{tag}@{found}", pin["raw"])}
    else:
        doc["targets"] = {"pin": pin_target(entry, entry["key"], tag, pin["raw"])}
        if entry.get("checksumKey"):
            doc["targets"]["checksum"] = pin_target(entry, entry["checksumKey"], found, pin["checksum"])
    return doc


def render(chosen: list[dict], out: pathlib.Path, exact: dict[str, str] | None = None, **kw) -> None:
    out.mkdir(parents=True, exist_ok=True)
    for entry in chosen:
        name = pipeline_name(entry)
        doc = manifest(entry, pattern=(exact or {}).get(name), **kw)
        (out / f"{entry['family']}--{entry['name']}.yaml").write_text(yaml.safe_dump(doc, sort_keys=False, width=1000))


# ── Apps that run on a server ──────────────────────────────────────────────
#
# Some entries are apps of a server another entry of the same version file
# pins: Nextcloud's apps, staged in its image. Each release of such an app
# runs on a range of server versions, and a minor release may drop one, so
# following an app's own series alone can stage a release the pinned server
# refuses to enable (#546). Such an app moves to the newest release that runs
# on the server as this run leaves it, within its series and old enough; if
# the release it pins no longer runs there, that is a step down.

NEXTCLOUD = "docker.io/library/nextcloud"
NEXTCLOUD_APPS = "https://apps.nextcloud.com/api/v1/platform/{version}/apps.json"
AGE = re.compile(r"^(\d+)([smhdw])$")


def in_series(version: str, series: str | None) -> bool:
    """version is in series (18.x, 0.20.x), or there is none."""
    if not series:
        return True
    return version.split(".")[: len(series.split(".")) - 1] == series.split(".")[:-1]


def old_enough(created: str, min_age: str | None, now: datetime.datetime) -> bool:
    """A release made at created is min_age (7d, 12h) old at now."""
    if not min_age:
        return True
    m = AGE.match(min_age)
    if not m:
        raise SystemExit(f"--min-age {min_age!r} is not like 7d or 12h")
    seconds = int(m.group(1)) * {"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800}[m.group(2)]
    made = datetime.datetime.fromisoformat(created.replace("Z", "+00:00"))
    return (now - made).total_seconds() >= seconds


def stable(version: str) -> bool:
    return bool(re.fullmatch(r"\d+\.\d+\.\d+", version))


def newest_that_runs(releases: list[dict], series: str | None, min_age: str | None, now: datetime.datetime) -> str:
    """Of an app's releases that run on the server ({version, created}), the
    newest stable one in series and old enough; "" if there is none."""
    fit = [
        r["version"]
        for r in releases
        if stable(r["version"]) and in_series(r["version"], series) and old_enough(r["created"], min_age, now)
    ]
    return max(fit, key=core_key, default="")


def nextcloud_apps(server: str, cache: dict[str, dict]) -> dict[str, list[dict]]:
    """Per app id, its releases that run on Nextcloud server, as Nextcloud's
    app store lists them for that version."""
    if server not in cache:
        with fetch(NEXTCLOUD_APPS.format(version=server)) as res:
            apps = json.load(res)
        cache[server] = {
            a["id"]: [{"version": r["version"], "created": r["created"]} for r in a.get("releases") or []
                      if not r.get("isNightly")]
            for a in apps
        }
    return cache[server]


def keep_to_server(rows: list[dict], min_age: str | None, lookup=nextcloud_apps, now: datetime.datetime | None = None) -> None:
    """Moves each app row's due to the newest release that runs on its
    server, as the server row leaves it."""
    now = now or datetime.datetime.now(datetime.timezone.utc)
    cache: dict[str, dict] = {}
    for server in [r for r in rows if r["entry"]["source"] == "oci" and r["entry"]["repository"] == NEXTCLOUD]:
        version = server["due"] if is_due(server) and not server["entry"].get("hold") else server["pinned"]
        apps = [
            r for r in rows
            if r is not server and r["entry"]["versionFile"] == server["entry"]["versionFile"]
            and r["entry"]["source"].startswith("github-")
        ]
        if not apps:
            continue
        try:
            store = lookup(version, cache)
        except (OSError, ValueError) as err:
            for r in apps:
                r["due"], r["waits"] = "", f"which releases run on Nextcloud {version} was not read: {err}"
            continue
        for r in apps:
            e = r["entry"]
            if e.get("hold"):
                continue
            app = e["repository"].split("/", 1)[1]
            best = newest_that_runs(store.get(app, []), e.get("series"), min_age, now)
            want = r["due"] or r["pinned"]
            runs = {x["version"] for x in store.get(app, [])}
            if not best:
                r["due"], r["waits"] = "", f"no release in {e.get('series') or 'any series'} runs on Nextcloud {version}"
            elif want not in runs or core_key(best) < core_key(want):
                r["due"] = best
            r["down"] = r["pinned"] not in runs
            r["server"] = f"Nextcloud {version}"


# ── Running updatecli ──────────────────────────────────────────────────────


def updatecli() -> str:
    found = os.environ.get("UPDATECLI") or shutil.which("updatecli")
    if not found:
        sys.exit("updatecli is not on PATH; set UPDATECLI to it")
    return found


def run(command: str, config: pathlib.Path) -> tuple[int, dict[str, dict]]:
    """Runs updatecli; returns its exit code and, per pipeline name, what its
    sources found."""
    shutil.rmtree(REPORTS, ignore_errors=True)
    done = subprocess.run(
        [
            updatecli(),
            "pipeline",
            command,
            "--config",
            str(config),
            "--export-report-to-yaml",
            "--disable-udash-report",
        ],
        cwd=REPO,
        check=False,
        stdout=sys.stderr,
    )
    found: dict[str, dict] = {}
    for report in REPORTS.glob("*/*.yaml"):
        doc = yaml.safe_load(report.read_text()) or {}
        sources = doc.get("sources") or {}
        version = sources.get("version") or {}
        again = sources.get("pinned") or {}
        # A report holds what a source found before its transformers ran:
        # the tag as upstream writes it, a digest with its "@".
        tag = TAG.match(str(version.get("information") or ""))
        checksum = re.search(r"sha256:[0-9a-f]{64}|[0-9a-f]{40,64}", str(again.get("information") or ""))
        found[doc.get("name", "")] = {
            "version": tag.group("core") if tag else "",
            "ok": version.get("result") == "✔" and bool(tag),
            "error": doc.get("err") or version.get("description") or "",
            "pinned": checksum.group() if checksum and again.get("result") == "✔" else "",
        }
    return done.returncode, found


def breaking(entry: dict, old: str, new: str) -> bool:
    a, b = old.split("."), new.split(".")
    if len(a) != 3 or len(b) != 3 or a[0] != b[0]:
        return True
    return entry.get("scheme", "semver") == "semver-0" and a[0] == "0" and a[1] != b[1]


def survey(chosen: list[dict], min_age: str | None) -> list[dict]:
    """Per entry: pinned, newest, newest old enough, and whether upstream
    still gives the pinned checksum; through updatecli dry runs."""
    rows = []
    if not chosen:
        return rows
    live = [e for e in chosen if not e.get("hold")]
    with tempfile.TemporaryDirectory() as tmp:
        newest_dir, due_dir = pathlib.Path(tmp, "newest"), pathlib.Path(tmp, "due")
        render(chosen, newest_dir)
        _, newest = run("diff", newest_dir)
        due = {}
        if live and min_age:
            # Asked from the oldest release on, not from the pin: a pin
            # younger than min_age (a security fast-path pin), with nothing
            # newer old enough either, would leave a source that starts at
            # the pin with no release at all, which updatecli reports as a
            # failure (#579). What is found below the pin is not due.
            below = {pipeline_name(e): e.get("series") or ">=0.0.0" for e in live}
            render(live, due_dir, exact=below, min_age=min_age)
            _, due = run("diff", due_dir)
    for entry in chosen:
        name, pin = pipeline_name(entry), pinned(entry)
        n = newest.get(name, {})
        d = due.get(name, {}) if min_age else (n if entry in live else {})
        found = d.get("version") if d.get("ok") else ""
        if found and not entry.get("series") and core_key(found) < core_key(pin["core"]):
            found = ""
        again = n.get("pinned", "")
        rows.append(
            {
                "entry": entry,
                "pinned": pin["core"],
                "newest": n.get("version") if n.get("ok") else "",
                "due": found,
                "error": "" if n.get("ok") else (n.get("error") or "no answer"),
                "moved": bool(again) and again != pin["checksum"],
                "waits": "",
            }
        )
    keep_to_server(rows, min_age)
    by_name = {pipeline_name(r["entry"]): r for r in rows}
    for group in lockstep(chosen):
        members = [by_name[pipeline_name(e)] for e in group]
        if len({m["due"] or m["pinned"] for m in members}) > 1:
            said = ", ".join(f"{m['entry']['name']} {m['due'] or m['pinned']}" for m in members)
            for m in members:
                m["due"], m["waits"] = "", f"one release, not at one version yet ({said})"
    return rows


def newer_lines(line: dict) -> dict:
    """The branches of a line's repository that are lines of the same shape
    (19.0: two numbers), and the newest of them."""
    try:
        listed = subprocess.run(
            ["git", "ls-remote", "--heads", f"https://github.com/{line['repository']}.git"],
            capture_output=True,
            text=True,
            check=True,
            timeout=120,
        ).stdout
    except (subprocess.SubprocessError, OSError) as err:
        return {"line": line, "newest": "", "error": str(err)[:80]}
    shape = len(line["line"].split("."))
    names = [ref.rsplit("refs/heads/", 1)[-1] for ref in listed.split()]
    found = [n for n in names if re.fullmatch(r"\d+(?:\.\d+)*", n) and len(n.split(".")) == shape]
    if not found:
        return {"line": line, "newest": "", "error": f"no branch like {line['line']}"}
    return {"line": line, "newest": max(found, key=core_key), "error": ""}


def core_key(version: str) -> tuple[int, ...]:
    return tuple(int(x) for x in version.split("."))


def is_due(row: dict) -> bool:
    """A newer release is due; an older one only where the pinned release no
    longer runs on its server (keep_to_server). A release newer than the one
    old enough to adopt is no reason to go back to that one."""
    if not row["due"] or row["due"] == row["pinned"]:
        return False
    return row.get("down", False) or core_key(row["due"]) > core_key(row["pinned"])


# ── What follows from a moved pin ──────────────────────────────────────────


def image_jobs() -> list[tuple[str, list[pathlib.Path]]]:
    """Per image CI builds: its version file, and the charts packaged in the
    same job with that image's tag."""
    out = []
    for workflow in sorted((REPO / ".github" / "workflows").glob("*.y*ml")):
        jobs = (yaml.safe_load(workflow.read_text()) or {}).get("jobs") or {}
        for job in jobs.values():
            matrix = (job.get("strategy") or {}).get("matrix") or {}
            combos = [{}]
            for key, values in matrix.items():
                if isinstance(values, list):
                    combos = [{**c, key: v} for c in combos for v in values]
            for combo in combos:

                def expand(text: str, combo: dict = combo) -> str:
                    return re.sub(
                        r"\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}", lambda m: str(combo.get(m.group(1), "")), text
                    )

                steps = job.get("steps") or []
                charts = [
                    REPO / expand(str((s.get("with") or {})["dir"]))
                    for s in steps
                    if s.get("uses") == "./.github/actions/chart" and (s.get("with") or {}).get("pin-image-tag")
                ]
                for s in steps:
                    versions = expand(str((s.get("with") or {}).get("versions") or ""))
                    if s.get("uses") == "./.github/actions/image" and versions:
                        out.append((versions, charts))
    return out


def next_image_tag(tag: str, moved: list[tuple[str, str]]) -> str:
    """IMAGE_TAG after pins of its version file moved, as (old, new) versions.
    The tag starts with the version of the app the image is of: when that
    moved, the tag takes the new version and its build counter starts over;
    when something else in the image moved, the counter goes up."""
    parts = TAG.match(tag)
    if not parts:
        return tag
    suffix = parts.group("suffix")
    counter = re.search(r"\d+$", suffix)
    for old, new in moved:
        if old == parts.group("core") and new != old:
            return parts.group("prefix") + new + (suffix[: counter.start()] + "1" if counter else suffix)
    if counter:
        return parts.group("prefix") + parts.group("core") + suffix[: counter.start()] + str(int(counter.group()) + 1)
    return f"{tag}-1"


def bump_chart(chart: pathlib.Path) -> str:
    file = chart / "Chart.yaml"
    text = file.read_text()
    found = re.search(r"(?m)^version:\s*[\"']?(\d+)\.(\d+)\.(\d+)[\"']?\s*$", text)
    if not found:
        raise SystemExit(f"{file}: no version to raise")
    new = f"{found.group(1)}.{found.group(2)}.{int(found.group(3)) + 1}"
    file.write_text(text[: found.start()] + f"version: {new}" + text[found.end() :])
    return new


def bump_profile(path: pathlib.Path) -> str:
    """The next development number of a profile whose bundle changed:
    0.5.4 and 0.5.4-dev both become 0.5.5-dev (docs/releasing.md)."""
    text = path.read_text()
    found = re.search(r'(?m)^  version: "(\d+)\.(\d+)\.(\d+)(?:-dev)?"$', text)
    if not found:
        raise SystemExit(f"{path}: no spec.version to raise")
    new = f"{found.group(1)}.{found.group(2)}.{int(found.group(3)) + 1}-dev"
    path.write_text(text[: found.start()] + f'  version: "{new}"' + text[found.end() :])
    return new


def follow_copies(entry: dict, was: dict, now: dict) -> bool:
    """A profile that runs the image a chart pins in a Job of its own names it
    again, as repository:tag@digest: that copy moves with the pin. Comments
    stay as they are."""
    if entry["source"] != "oci" or (was["tag"], was["checksum"]) == (now["tag"], now["checksum"]):
        return False
    path = entry["path"]
    old = re.compile(copy_of(entry["repository"]))
    new = f"{entry['repository']}:{now['tag']}@{now['checksum']}"
    lines = path.read_text().split("\n")
    changed = [
        line
        if line.lstrip().startswith("#") or f"{entry['repository']}:{was['tag']}" not in line
        else old.sub(new, line)
        for line in lines
    ]
    if changed == lines:
        return False
    path.write_text("\n".join(changed))
    return True


def move_chart(path: pathlib.Path, name: str, old: str, new: str) -> bool:
    """A profile that installs the mirrored upstream chart name at old names
    new instead: the chart CI mirrors once the pin has moved."""
    from _artefacts import chart_uses

    text = path.read_text()
    spec = (yaml.safe_load(text) or {}).get("spec") or {}
    if not any(
        str(c.get("repository") or "").rstrip("/") == OWN_CHARTS and c.get("name") == name and str(c.get("version")) == old
        for _, c, _ in chart_uses(spec)
    ):
        return False
    line = re.compile(rf"""(?m)^(\s{{3,}}version:\s*["']?){re.escape(old)}(["']?\s*(?:#.*)?)$""")
    path.write_text(line.sub(rf"\g<1>{new}\g<2>", text))
    return True


def follow(before: dict[str, dict], chosen: list[dict]) -> list[str]:
    """After updatecli moved pins: IMAGE_TAG of every image whose version
    file changed, the patch version of every chart that carries a changed
    image or changed values, and a profile's own copies of a moved image,
    with its spec.version. Returns what it did, for the log."""
    moved: dict[str, list[tuple[str, str]]] = {}
    touched: set[pathlib.Path] = set()
    for entry in chosen:
        was, now = before[pipeline_name(entry)], pinned(entry)
        if (was["raw"], was["checksum"]) != (now["raw"], now["checksum"]):
            moved.setdefault(entry["versionFile"], []).append((was["core"], now["core"]))
            if follow_copies(entry, was, now) or REPO / entry["versionFile"] == entry["path"]:
                touched.add(entry["path"])
    done, charts = [], set()
    for file, moves in sorted(moved.items()):
        if pathlib.Path(file).name == "UPSTREAM":
            name = read_pin(REPO / file, "CHART_NAME") or ""
            for path, _, _ in profiles():
                if move_chart(path, name, moves[0][0], moves[-1][1]):
                    done.append(f"{path.relative_to(REPO)}: chart {name} {moves[0][0]} -> {moves[-1][1]}")
                    touched.add(path)
    for path in sorted(touched):
        done.append(f"{path.relative_to(REPO)}: spec.version {bump_profile(path)}")
    jobs = image_jobs()
    for file, moves in sorted(moved.items()):
        path = REPO / file
        if path.suffix == ".env":
            tag = read_pin(path, "IMAGE_TAG")
            if tag:
                new = next_image_tag(tag, moves)
                write_env(path, "IMAGE_TAG", new)
                done.append(f"{file}: IMAGE_TAG {tag} -> {new}")
            charts.update(c for versions, beside in jobs if versions == file for c in beside)
        else:
            charts.update(p for p in path.parents if (p / "Chart.yaml").is_file() and p != REPO)
    for chart in sorted(charts):
        done.append(f"{(chart / 'Chart.yaml').relative_to(REPO)}: version {bump_chart(chart)}")
    return done


# ── Report ─────────────────────────────────────────────────────────────────


def source_link(entry: dict, version: str = "") -> str:
    if entry["source"].startswith("github-"):
        base = f"https://github.com/{entry['repository']}"
        if not version:
            return f"[{entry['repository']}]({base})"
        page = "releases/tag" if entry["source"] == "github-releases" else "tree"
        return f"[{version}]({base}/{page}/v{version})"
    return version or f"`{entry['repository']}`"


# The products endoflife.date lists, by the repository an entry names. An entry
# whose repository is not here gets no date.
END_OF_LIFE = {
    "docker.io/library/nextcloud": "nextcloud",
    "docker.io/roundcube/roundcubemail": "roundcube",
    "docker.io/valkey/valkey": "valkey",
}


def end_of_life(entry: dict, version: str, cache: dict[str, list]) -> str:
    """What endoflife.date says of the release line a version is of: when it
    ends, or that it has ended. Empty when the product or the line is not
    listed, or the service does not answer: a report is written either way."""
    product = END_OF_LIFE.get(entry["repository"])
    if not product or not version:
        return ""
    if product not in cache:
        try:
            with fetch(f"https://endoflife.date/api/v1/products/{product}") as answer:
                cache[product] = json.load(answer)["result"]["releases"]
        except (OSError, ValueError, KeyError):
            cache[product] = []
    lines = [r for r in cache[product] if version == r["name"] or version.startswith(r["name"] + ".")]
    if not lines:
        return ""
    line = max(lines, key=lambda r: len(r["name"]))
    if line.get("isEol"):
        return f"**{line['name']} is past its end of life**" + (f" ({line['eolFrom']})" if line.get("eolFrom") else "")
    return f"{line['name']} ends {line['eolFrom']}" if line.get("eolFrom") else ""


def dashboard(
    rows: list[dict], min_age: str, on_lines: list[dict] | None = None, without: list[dict] | None = None
) -> str:
    ends: dict[str, list] = {}
    lines = [
        "What the catalog pins, against what upstream has released. Written by "
        "`scripts/upstream.py report` (`.github/workflows/upstream.yaml`); edits here are overwritten.",
        "",
        f"A release is due once it is {min_age} old. Due updates go into the monthly pull request "
        "(label `upstream-update`); a person can start one at any time from the Actions tab or with "
        "`gh workflow run upstream.yaml -f mode=pull-request`. Where a release line ends is "
        "[endoflife.date](https://endoflife.date)'s, for the products it lists.",
        "",
        "| App | Source | Pinned | Newest | Due | Status | Maintainer |",
        "|---|---|---|---|---|---|---|",
    ]
    for r in sorted(rows, key=lambda r: (r["entry"]["family"], r["entry"]["name"])):
        e = r["entry"]
        if r["error"]:
            status = f"not read: {r['error'][:80]}"
        elif e.get("hold"):
            status = f"held: {e['hold']['reason']}"
        elif r["waits"]:
            status = f"waits: {r['waits']}"
        elif is_due(r) and core_key(r["due"]) < core_key(r["pinned"]):
            status = f"due back: {r['pinned']} does not run on {r['server']}"
        elif is_due(r):
            status = "update due" + (" (breaking)" if breaking(e, r["pinned"], r["due"]) else "")
        elif r["newest"] == r["pinned"]:
            status = "current"
        else:
            status = "newer, not due yet"
        if e.get("series"):
            status += f"; follows {e['series']}"
        if r.get("server"):
            status += f"; runs on {r['server']}"
        if ended := end_of_life(e, r["pinned"], ends):
            status += f"; {ended}"
        if r["moved"]:
            status += f"; **upstream moved {r['pinned']}**: its {e['checksum']} is no longer the pinned one"
        newest = source_link(e, r["newest"]) if r["newest"] else "?"
        due = r["due"] if is_due(r) else "—"
        lines.append(
            f"| {e['family']} | {e['name']}, {source_link(e)} | {r['pinned']} | {newest} | {due} | {status} "
            f"| {e['maintainer']} |"
        )
    for r in sorted(on_lines or [], key=lambda r: r["line"]["family"]):
        line = r["line"]
        base = f"https://github.com/{line['repository']}"
        if r["error"]:
            status = f"not read: {r['error']}"
        elif core_key(r["newest"]) > core_key(line["line"]):
            status = f"**new line {r['newest']}** (breaking): moving to it is a migration a person does"
        else:
            status = "current line"
        newest = f"[{r['newest']}]({base}/tree/{r['newest']})" if r["newest"] else "?"
        lines.append(
            f"| {line['family']} | line, [{line['repository']}]({base}) | {line['line']} | {newest} | — "
            f"| {status} | — |"
        )
    if without:
        lines += ["", "Profiles that follow no upstream source here, and why:", "", "| Profile | Why |", "|---|---|"]
        lines += [f"| {w['profile']} | {w['reason']} |" for w in sorted(without, key=lambda w: w["profile"])]
    return "\n".join(lines) + "\n"


def write_issue(text: str) -> None:
    found = subprocess.run(
        [
            "gh",
            "issue",
            "list",
            "--label",
            LABEL,
            "--state",
            "open",
            "--search",
            f'"{ISSUE_TITLE}" in:title',
            "--json",
            "number,title",
        ],
        cwd=REPO,
        capture_output=True,
        text=True,
        check=True,
    )
    issues = [i for i in json.loads(found.stdout) if i["title"] == ISSUE_TITLE]
    if issues:
        subprocess.run(["gh", "issue", "edit", str(issues[0]["number"]), "--body", text], cwd=REPO, check=True)
    else:
        subprocess.run(
            ["gh", "issue", "create", "--title", ISSUE_TITLE, "--label", LABEL, "--body", text], cwd=REPO, check=True
        )


# ── Security: findings a newer release fixes ───────────────────────────────
#
# Every night, apart from the monthly pull request: what is known to be wrong
# with each pinned release, and whether upstream's newest release in the
# source's series is without it. Such a release is taken at once, whatever
# its age. An image is scanned with Trivy, pinned and newest; a GitHub
# source is matched against its repository's published advisories.

SECURITY_BRANCH = "upstream/security"
SEVERITIES = ("CRITICAL", "HIGH")
# GitHub sorts code scanning alerts by this score (CVSS-like).
SECURITY_SEVERITY = {"CRITICAL": "9.5", "HIGH": "8.0"}
ADVISORIES = "https://api.github.com/repos/{repository}/security-advisories?state=published&per_page=100"


def trivy() -> str:
    found = os.environ.get("TRIVY") or shutil.which("trivy")
    if not found:
        sys.exit("trivy is not on PATH; set TRIVY to it")
    return found


def scan(ref: str) -> dict[str, dict]:
    """The HIGH and CRITICAL vulnerabilities Trivy finds in an image, by id,
    with the packages that carry each."""
    done = subprocess.run(
        [
            trivy(),
            "image",
            "--quiet",
            "--format",
            "json",
            "--scanners",
            "vuln",
            "--severity",
            ",".join(SEVERITIES),
            ref,
        ],
        capture_output=True,
        text=True,
        check=False,
        timeout=1800,
    )
    if done.returncode:
        raise OSError(f"trivy could not scan {ref}: {done.stderr.strip()[-200:]}")
    found: dict[str, dict] = {}
    for result in json.loads(done.stdout).get("Results") or []:
        for v in result.get("Vulnerabilities") or []:
            item = found.setdefault(
                v["VulnerabilityID"],
                {
                    "id": v["VulnerabilityID"],
                    "severity": v.get("Severity", "HIGH"),
                    "title": v.get("Title") or "",
                    "url": v.get("PrimaryURL") or "",
                    "packages": [],
                },
            )
            if SEVERITIES.index(v.get("Severity", "HIGH")) < SEVERITIES.index(item["severity"]):
                item["severity"] = v["Severity"]
            fixed = f", fixed in {v['FixedVersion']}" if v.get("FixedVersion") else ", no fix yet"
            package = f"{v['PkgName']} {v.get('InstalledVersion', '')}{fixed}"
            if package not in item["packages"]:
                item["packages"].append(package)
    return found


def loose_key(version: str) -> tuple[int, ...]:
    """A version's numbers, padded to three: v1.2 is (1, 2, 0)."""
    found = re.match(r"v?(\d+(?:\.\d+)*)", version.strip())
    numbers = [int(x) for x in found.group(1).split(".")] if found else [0]
    return tuple((numbers + [0, 0, 0])[: max(3, len(numbers))])


def affects(spans: str, version: str) -> bool:
    """version is in a range as GitHub's advisories write it:
    ">= 0.13.0, < 0.13.5", "<= 2.1", "= 1.0.0"."""
    ops = {
        ">=": lambda a, b: a >= b,
        "<=": lambda a, b: a <= b,
        ">": lambda a, b: a > b,
        "<": lambda a, b: a < b,
        "=": lambda a, b: a == b,
    }
    have = loose_key(version)
    for part in spans.split(","):
        found = re.fullmatch(r"\s*(>=|<=|>|<|=)?\s*(\S+)\s*", part)
        if not found:
            return False
        if not ops[found.group(1) or "="](have, loose_key(found.group(2))):
            return False
    return True


def advisories(repository: str, cache: dict[str, list]) -> list[dict]:
    """A GitHub repository's published HIGH and CRITICAL advisories, with
    the version ranges each affects."""
    if repository not in cache:
        headers = {"User-Agent": "upstream-check", "Accept": "application/vnd.github+json"}
        if os.environ.get("GITHUB_TOKEN"):
            headers["Authorization"] = f"Bearer {os.environ['GITHUB_TOKEN']}"
        request = urllib.request.Request(ADVISORIES.format(repository=repository), headers=headers)
        with urllib.request.urlopen(request, timeout=120) as answer:
            listed = json.load(answer)
        cache[repository] = [
            {
                "id": a["ghsa_id"],
                "severity": a["severity"].upper(),
                "title": a.get("summary") or "",
                "url": a.get("html_url") or "",
                "cve": a.get("cve_id") or "",
                "ranges": [
                    v["vulnerable_version_range"]
                    for v in a.get("vulnerabilities") or []
                    if v.get("vulnerable_version_range")
                ],
            }
            for a in listed
            if (a.get("severity") or "").upper() in SEVERITIES
        ]
    return cache[repository]


def image_ref(entry: dict, version: str) -> str:
    pin = pinned(entry)
    return f"{entry['repository']}:{pin['prefix']}{version}{pin['suffix']}"


def security(chosen: list[dict]) -> tuple[list[dict], list[tuple[dict, str]], list[str]]:
    """Every HIGH and CRITICAL finding in what the catalog pins, each with
    what fixes it; the pins to move, as (entry, version); and what could not
    be read. A held source, and one that moves together with another that is
    not at the same version yet, are reported and not moved."""
    rows = survey(chosen, None)
    findings: list[dict] = []
    moves: dict[str, tuple[dict, str]] = {}
    errors: list[str] = []
    known: dict[str, list] = {}
    for r in rows:
        e = r["entry"]
        if r["error"]:
            errors.append(f"{pipeline_name(e)}: {r['error']}")
            continue
        pin = pinned(e)
        movable = not e.get("hold") and not r["waits"]
        ahead = bool(r["newest"]) and core_key(r["newest"]) > core_key(r["pinned"])
        newer = r["due"] if is_due(r) else r["newest"] if ahead else ""
        # What would fix it: a newer release, or the pinned one rebuilt.
        then = newer or (r["pinned"] if r["moved"] and e["source"] == "oci" else "")
        why = f"held: {e['hold']['reason']}" if e.get("hold") else f"waits: {r['waits']}" if r["waits"] else ""
        try:
            if e["source"] == "oci":
                now = scan(f"{e['repository']}@{pin['checksum']}")
                after = scan(image_ref(e, then)) if now and then else None
                found = [{**f, "fixed": after is not None and f["id"] not in after} for f in now.values()]
            elif e["source"].startswith("github-"):
                found = [
                    {
                        **a,
                        "packages": [f"{e['repository']} {r['pinned']}"],
                        "fixed": bool(then) and not any(affects(x, then) for x in a["ranges"]),
                    }
                    for a in advisories(e["repository"], known)
                    if any(affects(x, r["pinned"]) for x in a["ranges"])
                ]
            else:
                # A Helm chart: its images are entries of their own, and a
                # chart repository publishes no advisories; nor does a
                # Maven repository.
                found = []
        except (OSError, ValueError, subprocess.SubprocessError) as err:
            errors.append(f"{pipeline_name(e)}: {err}")
            continue
        for f in found:
            if not f["fixed"]:
                f["state"] = f"not fixed in {then}" if then else "no newer release yet"
            elif then == r["pinned"]:
                f["state"] = f"fixed by upstream's rebuild of {r['pinned']}" + (f"; not taken, {why}" if why else "")
            else:
                f["state"] = f"fixed in {then}" + (f"; not taken, {why}" if why else "")
            findings.append({**f, "entry": e, "pinned": r["pinned"]})
        if movable and any(f["fixed"] for f in found):
            moves[pipeline_name(e)] = (e, then)
    # One release seen twice moves as one: the partners of a moved entry
    # move to the same version, which survey made sure they have.
    by_name = {pipeline_name(r["entry"]): r for r in rows}
    for group in lockstep(chosen):
        names = [pipeline_name(e) for e in group]
        hit = [moves[n][1] for n in names if n in moves]
        if hit:
            for n in names:
                if not by_name[n]["entry"].get("hold") and core_key(hit[0]) > core_key(by_name[n]["pinned"]):
                    moves[n] = (by_name[n]["entry"], hit[0])
    return findings, list(moves.values()), errors


def pin_line(entry: dict) -> int:
    """The line of the version file that holds the pin."""
    text = (REPO / entry["versionFile"]).read_text()
    if entry["versionFile"].endswith((".yaml", ".yml")):
        found = re.search(yaml_line(entry["key"], pinned(entry)["raw"]), text)
    else:
        found = re.search(rf"(?m)^{re.escape(entry['key'])}=", text)
    return text.count("\n", 0, found.start()) + 1 if found else 1


def sarif(findings: list[dict]) -> dict:
    """The findings as SARIF, for GitHub's code scanning: one alert per
    finding, at the line of the pin."""
    rules: dict[str, dict] = {}
    results = []
    for f in findings:
        e = f["entry"]
        rule = rules.setdefault(
            f["id"],
            {
                "id": f["id"],
                "shortDescription": {"text": (f["title"] or f["id"])[:200]},
                "helpUri": f["url"] or f"https://github.com/advisories?query={f['id']}",
                "properties": {"tags": ["security", "upstream"], "security-severity": SECURITY_SEVERITY[f["severity"]]},
            },
        )
        if float(SECURITY_SEVERITY[f["severity"]]) > float(rule["properties"]["security-severity"]):
            rule["properties"]["security-severity"] = SECURITY_SEVERITY[f["severity"]]
        what = "; ".join(f["packages"][:5]) + (f" and {len(f['packages']) - 5} more" if len(f["packages"]) > 5 else "")
        results.append(
            {
                "ruleId": f["id"],
                "level": "error",
                "message": {
                    "text": f"{f['id']} ({f['severity']}) in {e['repository']} {f['pinned']}, pinned for "
                    f"{e['profile']}: {what}. {f['state'][0].upper()}{f['state'][1:]}."
                },
                "locations": [
                    {
                        "physicalLocation": {
                            "artifactLocation": {"uri": e["versionFile"]},
                            "region": {"startLine": pin_line(e)},
                        }
                    }
                ],
                "partialFingerprints": {"upstreamFinding/v1": f"{e['profile']}/{e['name']}/{f['id']}"},
            }
        )
    return {
        "$schema": "https://json.schemastore.org/sarif-2.1.0.json",
        "version": "2.1.0",
        "runs": [
            {
                "tool": {
                    "driver": {
                        "name": "upstream",
                        "informationUri": "https://github.com/gentian-org/gentian-apps/blob/develop/scripts/upstream.py",
                        "rules": list(rules.values()),
                    }
                },
                "results": results,
            }
        ],
    }


def security_summary(findings: list[dict], moves: list[tuple[dict, str]]) -> list[str]:
    """Per source with findings: how many, how many critical, and what fixes them."""
    out = []
    by: dict[str, list[dict]] = {}
    for f in findings:
        by.setdefault(pipeline_name(f["entry"]), []).append(f)
    moving = {pipeline_name(e): v for e, v in moves}
    for name, items in sorted(by.items()):
        critical = sum(1 for f in items if f["severity"] == "CRITICAL")
        fixed = sum(1 for f in items if f["fixed"])
        line = f"{name} {items[0]['pinned']}: {len(items)} finding(s), {critical} critical, {fixed} fixed upstream"
        if name in moving:
            line += f"; moves to {moving[name]}"
        out.append(line)
    return out


def security_pull_request(findings: list[dict], moves: list[tuple[dict, str]], followed: list[str]) -> None:
    moving = {pipeline_name(e) for e, _ in moves}
    fixes: dict[str, list[dict]] = {}
    for f in findings:
        if f["fixed"] and pipeline_name(f["entry"]) in moving:
            fixes.setdefault(pipeline_name(f["entry"]), []).append(f)
    title = "Upstream security updates: " + ", ".join(dict.fromkeys(f"{e['family']} {v}" for e, v in moves))
    body = [
        "Upstream releases that fix HIGH or CRITICAL findings in what the catalog pins "
        "(`scripts/upstream.py security`). They are taken whatever their age.",
        "",
        "| App | Source | From | To | Fixes |",
        "|---|---|---|---|---|",
    ]
    for e, version in moves:
        items = sorted(fixes.get(pipeline_name(e), []), key=lambda f: (SEVERITIES.index(f["severity"]), f["id"]))
        ids = ", ".join(f"[{f['id']}]({f['url']})" if f["url"] else f["id"] for f in items[:8])
        if len(items) > 8:
            ids += f" and {len(items) - 8} more"
        to = source_link(e, version) + (" (rebuilt)" if version == pinned(e)["core"] else "")
        ids = ids or "moves with the source beside it"
        body.append(f"| {e['family']} | {e['name']} | {pinned(e)['core']} | {to} | {ids} |")
    body += [
        "",
        "Each version comes with its checksum, read from upstream when this was written. What follows from them:",
        "",
        *[f"- {line}" for line in followed],
        "",
        "Every finding, fixed or not, is in the Security tab (code scanning, tool `upstream`).",
        "",
        "Review: read the release notes of every new version, and check the app in a develop cluster.",
    ]
    message = "fix(upstream): take upstream releases that fix security findings"
    open_pull_request(SECURITY_BRANCH, title, "\n".join(body), message)


# ── Develop builds: profiles on what a merged update built ─────────────────
#
# A profile on develop names a released chart and image until it is pointed at
# a develop build (docs/releasing.md). Once Apps CI has published the builds of
# a merged update, every profile that names a chart the update changed, or an
# image built from a versions.env it changed, is pointed at that commit's
# builds: the chart at <version>-develop.<sha7>, the image at develop-<sha7>.

BUILDS_BRANCH = "upstream/builds"
OWN_CHARTS = "oci://ghcr.io/gentian-org/charts"
OWN_IMAGES = "ghcr.io/gentian-org/"
DEVELOP_CHART = re.compile(r"-develop\.([0-9a-f]{7})$")
DEVELOP_IMAGE = re.compile(r"^develop-([0-9a-f]{7})$")


def validator(name: str):
    """One of the validators beside this script, as a module: they know
    where a profile names charts and images, and how CI builds them."""
    import importlib.util

    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), pathlib.Path(__file__).parent / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def built_by(commit: str) -> tuple[dict[str, str], set[str]]:
    """What a commit changed: its charts, by name with their version at that
    commit, and the images built from a versions.env it changed."""
    files = git("diff", "--name-only", f"{commit}~1", commit).split()
    charts = {}
    for pattern in ("charts/*/Chart.yaml", "images/*/chart/Chart.yaml", "apps/*/chart/Chart.yaml"):
        for path in REPO.glob(pattern):
            folder = str(path.parent.relative_to(REPO))
            if any(f.startswith(folder + "/") for f in files):
                meta = yaml.safe_load(git("show", f"{commit}:{path.relative_to(REPO)}")) or {}
                charts[str(meta["name"])] = str(meta["version"])
    images = {name for _, name, versions in validator("validate-image-tags").image_builds() if versions in files}
    return charts, images


def later_build(sha7: str, commit: str) -> bool:
    """sha7 is commit, or a commit after it: a profile on it stays."""
    found = subprocess.run(["git", "rev-parse", "--verify", "--quiet", f"{sha7}^{{commit}}"], cwd=REPO,
                           capture_output=True, text=True, check=False)
    if found.returncode:
        return False
    full = found.stdout.strip()
    return subprocess.run(["git", "merge-base", "--is-ancestor", commit, full], cwd=REPO, check=False).returncode == 0


def tag_lines(lines: list[str], name: str, old: str) -> list[int]:
    """The lines that hold the tag of the image gentian-org/<name> in a
    chart-style map: `tag: old` in the same block as its `repository:` or
    `name:`, at the same indentation."""
    own = re.compile(
        r"^(\s*)(?:repository|name):\s*[\"']?(?:ghcr\.io/)?gentian-org/" + re.escape(name) + r"[\"']?\s*(?:#.*)?$"
    )
    found = []
    for i, line in enumerate(lines):
        m = own.match(line)
        if not m:
            continue
        indent = len(m.group(1))
        tag = re.compile(rf"^ {{{indent}}}tag:\s*[\"']?{re.escape(old)}[\"']?\s*(?:#.*)?$")
        for step in (-1, 1):
            j = i + step
            while 0 <= j < len(lines):
                here = lines[j]
                if here.strip() and not here.lstrip().startswith("#") and len(here) - len(here.lstrip()) < indent:
                    break
                if tag.match(here):
                    found.append(j)
                j += step
    return sorted(set(found))


def point_profile(path: pathlib.Path, commit: str, charts: dict[str, str], images: set[str]) -> tuple[list[str], list[str]]:
    """Points one profile at commit's builds of charts and images. Returns
    what it changed, and what it could not."""
    from _artefacts import MISSING, chart_uses, image_exists, oci_chart, parse_image

    tags = validator("validate-image-tags")
    sha7 = commit[:7]
    text = path.read_text()
    spec = (yaml.safe_load(text) or {}).get("spec") or {}
    lines = text.split("\n")
    done, wrong = [], []
    at = path.relative_to(REPO)
    for where, chart, _ in chart_uses(spec):
        name, old = str(chart.get("name") or ""), str(chart.get("version") or "")
        if str(chart.get("repository") or "").rstrip("/") != OWN_CHARTS or name not in charts:
            continue
        new = f"{charts[name]}-develop.{sha7}"
        was = DEVELOP_CHART.search(old)
        if old == new or (was and later_build(was.group(1), commit)):
            continue
        if oci_chart(OWN_CHARTS, name, new, owned=True).state == MISSING:
            wrong.append(f"{at}: chart {name} {new} is not in the registry")
            continue
        hits = [
            i for i, line in enumerate(lines)
            if re.match(rf"^(\s{{3,}})version:\s*[\"']?{re.escape(old)}[\"']?\s*(#.*)?$", line)
        ]
        if not hits:
            wrong.append(f"{at}: {where}.version {old} is on no line of its own")
            continue
        for i in hits:
            lines[i] = lines[i].replace(old, new, 1)
        done.append(f"{at}: chart {name} {old} -> {new}")
    seen = set()
    for where, ref_text, _ in tags.profile_images(spec):
        if not ref_text or "@" in ref_text or (where, ref_text) in seen:
            continue
        seen.add((where, ref_text))
        ref = parse_image(ref_text)
        full = f"{ref.registry}/{ref.repository}" if ref else ""
        if not full.startswith(OWN_IMAGES) or full[len(OWN_IMAGES):] not in images:
            continue
        name, old, new = full[len(OWN_IMAGES):], ref.reference, f"develop-{sha7}"
        was = DEVELOP_IMAGE.match(old or "")
        if old == new or (was and later_build(was.group(1), commit)):
            continue
        if image_exists(parse_image(f"{full}:{new}"), owned=True).state == MISSING:
            wrong.append(f"{at}: image {full}:{new} is not in the registry")
            continue
        whole = [i for i, line in enumerate(lines) if ref_text in line and not line.lstrip().startswith("#")]
        hits = whole or tag_lines(lines, name, old)
        if not hits:
            wrong.append(f"{at}: {where} names {ref_text} on no line this can change")
            continue
        for i in hits:
            lines[i] = lines[i].replace(ref_text, f"{full}:{new}") if whole else lines[i].replace(old, new, 1)
        done.append(f"{at}: image {name} {old} -> {new}")
    if done:
        path.write_text("\n".join(lines))
        done.append(f"{at}: spec.version {bump_profile(path)}")
    return done, wrong


def point_builds(commit: str) -> tuple[list[str], list[str]]:
    """Points every profile at the builds of commit. Returns what changed
    and what could not."""
    commit = git("rev-parse", "--verify", f"{commit}^{{commit}}").strip()
    charts, images = built_by(commit)
    done, wrong = [], []
    if not charts and not images:
        return done, wrong
    for path, _, _ in profiles():
        changed, failed = point_profile(path, commit, charts, images)
        done += changed
        wrong += failed
    return done, wrong


def builds_pull_request(commit: str, done: list[str]) -> None:
    sha7 = commit[:7]
    body = [
        f"The profiles on develop that name a chart or image changed by {commit}, pointed at the builds Apps CI "
        f"published for it: a chart at `<version>-develop.{sha7}`, an image at `develop-{sha7}` "
        "(`scripts/upstream.py builds`, docs/releasing.md).",
        "",
        *[f"- {line}" for line in done],
        "",
        "Every build named is in the registry. Review: check the app in a develop cluster. A profile goes back to "
        "the released chart and image before develop is merged into main.",
    ]
    title = f"Profiles on the develop builds of {sha7}"
    open_pull_request(BUILDS_BRANCH, title, "\n".join(body), f"chore(upstream): profiles on the develop builds of {sha7}")


# ── Apply and pull request ─────────────────────────────────────────────────


def write_pins(targets: list[tuple[dict, str]]) -> list[str]:
    """Writes each entry's pin at the version given, with the checksum
    upstream gives for it now, and what follows. The pinned version again
    takes a rebuilt image's new digest."""
    due = [e for e, _ in targets]
    before = {pipeline_name(e): pinned(e) for e in due}
    with tempfile.TemporaryDirectory() as tmp:
        out = pathlib.Path(tmp)
        render(due, out, exact={pipeline_name(e): v for e, v in targets}, write=True)
        code, _ = run("apply", out)
    if code:
        raise SystemExit(f"updatecli apply ended with {code}; the working tree may hold part of the updates")
    return follow(before, due)


def apply(chosen: list[dict], min_age: str | None) -> tuple[list[dict], list[str]]:
    """Writes every due update into the working tree. Returns the rows that
    were due and what followed from them."""
    live = [e for e in chosen if not e.get("hold")]
    rows = [r for r in survey(live, min_age) if is_due(r)]
    if not rows:
        return [], []
    return rows, write_pins([(r["entry"], r["due"]) for r in rows])


def git(*args: str) -> str:
    return subprocess.run(["git", *args], cwd=REPO, check=True, capture_output=True, text=True).stdout


def pull_request(rows: list[dict], followed: list[str]) -> None:
    broken = [r for r in rows if breaking(r["entry"], r["pinned"], r["due"])]
    names = ", ".join(dict.fromkeys(f"{r['entry']['family']} {r['due']}" for r in broken))
    title = "Upstream updates" + (f" (breaking: {names})" if broken else "")
    body = [
        "Upstream releases that are due, from each profile's `spec.upstream` (`scripts/upstream.py`).",
        "",
        "| App | Source | From | To |",
        "|---|---|---|---|",
    ]
    for r in rows:
        e = r["entry"]
        mark = " **breaking**" if r in broken else ""
        body.append(f"| {e['family']} | {e['name']} | {r['pinned']} | {source_link(e, r['due'])}{mark} |")
    body += [
        "",
        "Each version comes with its checksum, read from upstream when this was written. What follows from them:",
        "",
        *[f"- {line}" for line in followed],
        "",
        "A profile on develop still pins its released chart and image. Once this is merged and Apps CI has "
        "published the builds, a pull request from upstream/builds points it at them (docs/releasing.md).",
        "",
        "Review: read the release notes of every breaking update, and check the app in a develop cluster.",
    ]
    open_pull_request(BRANCH, title, "\n".join(body), "chore(upstream): update to upstream releases")


def same_as_pushed(branch: str, changed: list[str]) -> bool:
    """The branch as pushed already holds these files as they are now, and
    nothing else: pushing again would only start its checks over."""
    if subprocess.run(["git", "fetch", "--depth", "2", "origin", branch], cwd=REPO, capture_output=True, check=False).returncode:
        return False
    theirs = set(git("diff", "--name-only", "FETCH_HEAD~1", "FETCH_HEAD").split())
    if theirs != set(changed):
        return False
    return not git("diff", "--name-only", "HEAD", "FETCH_HEAD", "--", *changed).strip()


def open_pull_request(branch: str, title: str, text: str, message: str) -> None:
    """Commits the working tree's changes on branch, from develop, pushes it,
    and opens its pull request into develop, or rewrites the open one."""
    changed = [line[3:] for line in git("status", "--porcelain").splitlines()]
    git("switch", "-C", branch)
    git("add", "--", *changed)
    git("commit", "-m", message)
    if not same_as_pushed(branch, changed):
        git("push", "--force", "origin", branch)
    listed = subprocess.run(
        ["gh", "pr", "list", "--head", branch, "--state", "open", "--json", "number"],
        cwd=REPO,
        check=True,
        capture_output=True,
        text=True,
    )
    numbers = [str(p["number"]) for p in json.loads(listed.stdout)]
    if numbers:
        subprocess.run(["gh", "pr", "edit", numbers[0], "--title", title, "--body", text], cwd=REPO, check=True)
    else:
        subprocess.run(
            [
                "gh",
                "pr",
                "create",
                "--base",
                "develop",
                "--head",
                branch,
                "--label",
                LABEL,
                "--title",
                title,
                "--body",
                text,
            ],
            cwd=REPO,
            check=True,
        )


def security_mode(chosen: list[dict], args: argparse.Namespace) -> int:
    findings, moves, errors = security(chosen)
    for line in security_summary(findings, moves):
        print(line)
    if args.sarif:
        pathlib.Path(args.sarif).write_text(json.dumps(sarif(findings), indent=1))
    if moves and (args.apply or args.pull_request):
        followed = write_pins(moves)
        for line in followed:
            print(line)
        if args.pull_request:
            security_pull_request(findings, moves, followed)
    elif not moves:
        print("no newer release fixes a finding")
    for err in errors:
        print(f"not read: {err}", file=sys.stderr)
    return 1 if errors else 0


def builds_mode(args: argparse.Namespace) -> int:
    if not args.commit:
        sys.exit("builds needs --commit, the merged update")
    commit = git("rev-parse", "--verify", f"{args.commit}^{{commit}}").strip()
    if not (args.apply or args.pull_request):
        charts, images = built_by(commit)
        print(f"{commit[:7]} changed charts {sorted(charts)} and images {sorted(images)}")
        before = git("status", "--porcelain")
    done, wrong = point_builds(commit)
    for line in done or ["no profile names a build this commit changed, or each is on it or a later one"]:
        print(line)
    for line in wrong:
        print(f"not moved: {line}", file=sys.stderr)
    if not (args.apply or args.pull_request) and done:
        changed = [line[3:] for line in git("status", "--porcelain").splitlines() if line not in before.splitlines()]
        git("checkout", "--", *changed)
    elif args.pull_request and done:
        builds_pull_request(commit, done)
    return 1 if wrong else 0


def main() -> int:
    global REPO
    if len(sys.argv) > 1 and sys.argv[1] == "newest":
        newest = maven_newest if ":" in sys.argv[3] else helm_newest
        print(newest(*sys.argv[2:6]))
        return 0
    if len(sys.argv) > 1 and sys.argv[1] == "verify":
        print(verify(*sys.argv[2:6]))
        return 0
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("mode", choices=["check", "report", "apply", "pull-request", "security", "builds"])
    ap.add_argument("--apps", default="", help="comma-separated profile families")
    ap.add_argument("--min-age", default="7d", help="how old a release must be to be due (updatecli age)")
    ap.add_argument("--any-age", action="store_true", help="a release is due as soon as it is out")
    ap.add_argument("--issue", action="store_true", help="report: write the dashboard issue instead of printing")
    ap.add_argument("--root", default=str(REPO), help="the catalog's checkout")
    ap.add_argument("--sarif", default="", help="security: write the findings as SARIF to this file")
    ap.add_argument("--apply", action="store_true", help="security, builds: write the changes into the working tree")
    ap.add_argument("--pull-request", action="store_true", help="security, builds: and open their pull request")
    ap.add_argument("--commit", default="", help="builds: the merged update whose develop builds profiles move to")
    args = ap.parse_args()
    REPO = pathlib.Path(args.root).resolve()
    apps = {a.strip() for a in args.apps.split(",") if a.strip()} or None
    chosen = entries(apps)
    on = release_lines(apps)

    without, wrong = unfollowed(apps)
    errors = [p for e in chosen for p in problems(e)] + [p for line in on for p in line_problems(line)] + wrong
    if apps and not chosen and not on and not without:
        errors.append(f"no profile of {sorted(apps)}")
    if errors:
        print("spec.upstream errors:\n", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1
    if args.mode == "check":
        count = len({e["profile"] for e in chosen})
        print(f"spec.upstream: {len(chosen)} source(s) in {count} profile(s), each one this script can follow")
        if on:
            print(f"{LINE_ANNOTATION}: {len(on)} profile(s) on a release line")
        if without:
            print(f"{NONE_ANNOTATION}: {len(without)} profile(s) follow no source, each saying why")
        return 0
    min_age = None if args.any_age else args.min_age
    if args.mode == "report":
        text = dashboard(survey(chosen, min_age), args.min_age, [newer_lines(line) for line in on], without)
        if args.issue:
            write_issue(text)
        else:
            print(text)
        return 0
    if (args.mode == "pull-request" or args.pull_request) and git("status", "--porcelain").strip():
        sys.exit("a pull request starts from a clean working tree")
    if args.mode == "security":
        return security_mode(chosen, args)
    if args.mode == "builds":
        return builds_mode(args)
    rows, followed = apply(chosen, min_age)
    if not rows:
        print("nothing is due")
        return 0
    for line in followed:
        print(line)
    if args.mode == "pull-request":
        pull_request(rows, followed)
    return 0


if __name__ == "__main__":
    sys.exit(main())
