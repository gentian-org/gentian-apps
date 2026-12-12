#!/usr/bin/env python3
"""Upstream releases, read from each profile's spec.upstream (gentian-os#1881).

A profile names the sources its app is built from, where the catalog pins
each version (one place, gentian-apps#448), and how a new release is verified.
This turns those entries into updatecli manifests and runs updatecli with
them, in one of three ways:

  check            every entry is well formed, and its version file and keys
                   exist. Run by CI; needs no network.
  report           what is behind upstream: for every source, the version
                   pinned, the newest release, the newest one old enough to
                   adopt, and whether it is held. Written to the dashboard
                   issue "Upstream" (--issue), or printed.
  pull-request     one pull request into develop with every update that is
                   due: the version, the checksum recomputed from the release,
                   IMAGE_TAG where it is the version, and the patch version of
                   the chart packaged beside the image. A release counts only
                   once it is --min-age old (7d); --any-age drops that for a
                   run a person starts. An update that breaks by the source's
                   scheme (a new major; with semver-0 also a new 0.x minor) is
                   named in the title.

  --apps a,b       only the profiles of these families (wordcraft, nextcloud).

updatecli itself finds the releases, filters them by age and version, edits
the files and opens the pull request; it is found on PATH, or at $UPDATECLI.
GITHUB_TOKEN is read for GitHub's API and, with pull-request, to push the
branch and open the pull request.

Sources handled: github-releases with checksum upstream-checksum-file or
sha256-of-asset. Others are refused by check until this handles them.
"""

from __future__ import annotations

import argparse
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

import yaml

REPO = pathlib.Path(__file__).resolve().parent.parent
WORKFLOW = REPO / ".github" / "workflows" / "apps-ci.yaml"
PIPELINE = "upstream"
LABEL = "upstream-update"
ISSUE_TITLE = "Upstream"
REPORTS = pathlib.Path("/tmp/updatecli/report")
NAME = re.compile(r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
SERIES = re.compile(r"^(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))?\.x$")
SEMVER = re.compile(r"^v?(\d+)\.(\d+)\.(\d+)(?:[-+].*)?$")
HANDLED = {("github-releases", "upstream-checksum-file"), ("github-releases", "sha256-of-asset")}
KINDS = {"github-releases", "github-tags", "oci", "helm"}
CHECKSUMS = {"sha256-of-asset", "upstream-checksum-file", "cosign", "digest", "commit"}


# ── Reading the entries ────────────────────────────────────────────────────


def entries(apps: set[str] | None = None) -> list[dict]:
    """Every spec.upstream entry, with the profile it is in and its family."""
    out = []
    for path in sorted(REPO.glob("profiles/**/profile.yaml")):
        doc = yaml.safe_load(path.read_text()) or {}
        family = ((doc.get("metadata") or {}).get("labels") or {}).get("gentianos.io/profile-family") or path.parts[-3]
        if apps and family not in apps:
            continue
        for entry in (doc.get("spec") or {}).get("upstream") or []:
            out.append({**entry, "profile": doc["metadata"]["name"], "family": family, "path": path})
    return out


def env_value(path: pathlib.Path, key: str) -> str | None:
    for line in path.read_text().splitlines():
        if line.startswith(f"{key}="):
            return line.split("=", 1)[1].strip().strip("\"'")
    return None


def problems(entry: dict) -> list[str]:
    """What is wrong with one entry: what the platform's schema refuses, and
    what this script cannot act on."""
    at = f"{entry['path'].relative_to(REPO)}: spec.upstream {entry.get('name')!r}"
    out = []
    for field in ("name", "source", "repository", "versionFile", "key", "checksum", "maintainer"):
        if not entry.get(field):
            out.append(f"{at}: {field} is required")
    if out:
        return out
    if not NAME.match(entry["name"]):
        out.append(f"{at}: name is not a DNS label")
    if entry["source"] not in KINDS:
        out.append(f"{at}: source {entry['source']!r} is none of {sorted(KINDS)}")
    if entry["checksum"] not in CHECKSUMS:
        out.append(f"{at}: checksum {entry['checksum']!r} is none of {sorted(CHECKSUMS)}")
    if entry.get("asset") and entry["source"] != "github-releases":
        out.append(f"{at}: asset is for source github-releases")
    if entry["checksum"] in ("sha256-of-asset", "upstream-checksum-file", "commit") and not entry.get("checksumKey"):
        out.append(f"{at}: checksum {entry['checksum']} needs checksumKey")
    if entry.get("series") and not SERIES.match(str(entry["series"])):
        out.append(f"{at}: series {entry['series']!r} is not like 18.x or 0.20.x")
    if entry.get("scheme", "semver") not in ("semver", "semver-0"):
        out.append(f"{at}: scheme is semver or semver-0")
    if "hold" in entry and len(str((entry.get("hold") or {}).get("reason") or "")) < 10:
        out.append(f"{at}: a hold says why, in reason (10 characters or more)")
    if (entry["source"], entry["checksum"]) not in HANDLED:
        out.append(
            f"{at}: scripts/upstream.py does not handle source {entry['source']} with checksum {entry['checksum']} yet"
        )
    if entry["source"] == "github-releases" and not entry.get("asset"):
        out.append(f"{at}: a release is read with its asset")
    if entry["source"] == "github-releases" and entry.get("asset") and "{version}" not in entry["asset"]:
        out.append(f"{at}: asset names the release's {{version}}")
    vf = REPO / entry["versionFile"]
    if not vf.is_file():
        out.append(f"{at}: versionFile {entry['versionFile']} does not exist")
        return out
    pinned = env_value(vf, entry["key"])
    if pinned is None:
        out.append(f"{at}: {entry['versionFile']} has no {entry['key']}")
    elif not SEMVER.match(pinned):
        out.append(f"{at}: {entry['key']}={pinned} is not a version")
    if entry.get("checksumKey") and env_value(vf, entry["checksumKey"]) is None:
        out.append(f"{at}: {entry['versionFile']} has no {entry['checksumKey']}")
    return out


# ── The charts packaged beside an image ────────────────────────────────────


def charts_beside(version_file: str) -> list[pathlib.Path]:
    """The charts CI packages in the job that builds the image of version_file."""
    jobs = (yaml.safe_load(WORKFLOW.read_text()) or {}).get("jobs") or {}
    found = []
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
            builds = [
                s
                for s in steps
                if s.get("uses") == "./.github/actions/image"
                and expand(str((s.get("with") or {}).get("versions") or "")) == version_file
            ]
            if not builds:
                continue
            for s in steps:
                given = s.get("with") or {}
                if s.get("uses") == "./.github/actions/chart" and given.get("pin-image-tag"):
                    found.append(REPO / expand(str(given["dir"])))
    return found


def next_patch(version: str) -> str:
    m = SEMVER.match(version)
    if not m:
        raise ValueError(f"chart version {version!r} is not a version")
    return f"{m.group(1)}.{m.group(2)}.{int(m.group(3)) + 1}"


# ── Manifests ──────────────────────────────────────────────────────────────


def constraint(entry: dict, pinned: str) -> str:
    """The versions to look at: the series, or anything from the pinned one."""
    if entry.get("series"):
        return str(entry["series"])
    return f">={pinned.lstrip('v')}"


def manifest(entry: dict, *, min_age: str | None, scm: dict | None, title: str, body: str) -> dict:
    vf = REPO / entry["versionFile"]
    pinned = env_value(vf, entry["key"]) or ""
    owner, repo = entry["repository"].split("/", 1)
    asset = entry["asset"].replace("{version}", '{{ source "version" }}')
    base = f'https://github.com/{owner}/{repo}/releases/download/v{{{{ source "version" }}}}'
    if entry["checksum"] == "upstream-checksum-file":
        command = (
            f'sh -c \'curl -fsSL "{base}/SHA256SUMS.txt" '
            f'| awk -v a="{asset}" "\\$2==a || \\$2==\\"*\\"a {{print \\$1}}" '
            f'| grep -E "^[0-9a-f]{{64}}$"\''
        )
    else:
        command = f'sh -c \'curl -fsSL "{base}/{asset}" | sha256sum | cut -d" " -f1\''

    release = {
        "owner": owner,
        "repository": repo,
        "token": '{{ requiredEnv "GITHUB_TOKEN" }}',
        "typefilter": {"release": True, "prerelease": False, "draft": False},
        "versionfilter": {"kind": "semver", "pattern": constraint(entry, pinned)},
    }
    if min_age:
        release["age"] = {"minimum": min_age}

    def file_target(key: str, sourceid: str, name: str) -> dict:
        target = {
            "name": f"{entry['versionFile']}: {name}",
            "kind": "file",
            "sourceid": sourceid,
            "spec": {
                "file": entry["versionFile"],
                "matchpattern": f"(?m)^{re.escape(key)}=.*$",
                "replacepattern": f'{key}={{{{ source "{sourceid}" }}}}',
            },
        }
        if scm:
            target["scmid"] = "apps"
        return target

    targets = {"version": file_target(entry["key"], "version", entry["key"])}
    targets["checksum"] = file_target(entry["checksumKey"], "checksum", entry["checksumKey"])
    if env_value(vf, "IMAGE_TAG") == pinned:
        targets["image-tag"] = file_target("IMAGE_TAG", "version", "IMAGE_TAG, which is the version")
    for chart in charts_beside(entry["versionFile"]):
        chart_file = chart / "Chart.yaml"
        current = str((yaml.safe_load(chart_file.read_text()) or {}).get("version") or "")
        target = {
            "name": f"{chart_file.relative_to(REPO)}: version {current} -> {next_patch(current)}, the image in it changed",
            "kind": "yaml",
            "disablesourceinput": True,
            "dependson": ["target#version"],
            "dependsonchange": True,
            "spec": {"file": str(chart_file.relative_to(REPO)), "key": "$.version", "value": next_patch(current)},
        }
        if scm:
            target["scmid"] = "apps"
        targets[f"chart-{chart.name}"] = target

    doc: dict = {
        "name": f"{entry['family']}: {entry['name']} ({entry['repository']})",
        "pipelineid": PIPELINE,
        "sources": {
            "version": {
                "name": f"newest release of {entry['repository']}" + (f" at least {min_age} old" if min_age else ""),
                "kind": "githubrelease",
                "spec": release,
                "transformers": [{"trimprefix": "v"}],
            },
            "checksum": {
                "name": f"SHA-256 of {entry['asset']}",
                "kind": "shell",
                "dependson": ["version"],
                "spec": {"command": command},
            },
        },
        "targets": targets,
    }
    if scm:
        doc["scms"] = {"apps": scm}
        doc["actions"] = {
            "pr": {
                "kind": "github/pullrequest",
                "scmid": "apps",
                "title": title,
                "spec": {"labels": [LABEL], "description": body},
            }
        }
    return doc


def render(chosen: list[dict], out: pathlib.Path, **kw) -> None:
    out.mkdir(parents=True, exist_ok=True)
    for entry in chosen:
        name = f"{entry['family']}--{entry['name']}.yaml"
        (out / name).write_text(yaml.safe_dump(manifest(entry, **kw), sort_keys=False, width=1000))


# ── Running updatecli ──────────────────────────────────────────────────────


def updatecli() -> str:
    found = os.environ.get("UPDATECLI") or shutil.which("updatecli")
    if not found:
        sys.exit("updatecli is not on PATH; set UPDATECLI to it")
    return found


def run(command: str, config: pathlib.Path) -> dict[str, dict]:
    """Runs updatecli and returns, per pipeline name, the version its source
    found (or the error)."""
    shutil.rmtree(REPORTS, ignore_errors=True)
    subprocess.run(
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
        source = ((doc.get("sources") or {}).get("version")) or {}
        found[doc.get("name", "")] = {
            "version": str(source.get("information") or "").lstrip("v"),
            "ok": source.get("result") == "✔",
            "error": doc.get("err") or source.get("description") or "",
        }
    return found


def breaking(entry: dict, old: str, new: str) -> bool:
    a, b = SEMVER.match(old), SEMVER.match(new)
    if not a or not b:
        return True
    if a.group(1) != b.group(1):
        return True
    return entry.get("scheme", "semver") == "semver-0" and a.group(1) == "0" and a.group(2) != b.group(2)


def pipeline_name(entry: dict) -> str:
    return f"{entry['family']}: {entry['name']} ({entry['repository']})"


def survey(chosen: list[dict], min_age: str | None) -> list[dict]:
    """Per entry: pinned, newest, newest old enough, through updatecli dry runs."""
    rows = []
    live = [e for e in chosen if not e.get("hold")]
    with tempfile.TemporaryDirectory() as tmp:
        newest_dir, due_dir = pathlib.Path(tmp, "newest"), pathlib.Path(tmp, "due")
        render(chosen, newest_dir, min_age=None, scm=None, title="", body="")
        newest = run("diff", newest_dir)
        render(live, due_dir, min_age=min_age, scm=None, title="", body="")
        due = run("diff", due_dir) if live else {}
    for entry in chosen:
        name = pipeline_name(entry)
        pinned = env_value(REPO / entry["versionFile"], entry["key"]) or ""
        n, d = newest.get(name, {}), due.get(name, {})
        rows.append(
            {
                "entry": entry,
                "pinned": pinned,
                "newest": n.get("version") if n.get("ok") else "",
                "due": d.get("version") if d.get("ok") else "",
                "error": "" if n.get("ok") else (n.get("error") or "no answer"),
            }
        )
    return rows


def release_link(entry: dict, version: str) -> str:
    return f"https://github.com/{entry['repository']}/releases/tag/v{version}"


def dashboard(rows: list[dict], min_age: str) -> str:
    lines = [
        "What the catalog pins, against what upstream has released. Written by "
        "`scripts/upstream.py report` (`.github/workflows/upstream.yaml`); edits here are overwritten.",
        "",
        f"A release is due once it is {min_age} old. Due updates go into the monthly pull request "
        "(label `upstream-update`); a person can start one at any time from the Actions tab or with "
        "`gh workflow run upstream.yaml -f mode=pull-request`.",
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
        elif r["newest"] == r["pinned"]:
            status = "current"
        elif r["due"] and r["due"] != r["pinned"]:
            status = "update due" + (" (breaking)" if breaking(e, r["pinned"], r["due"]) else "")
        else:
            status = "newer, not due yet"
        if e.get("series"):
            status += f"; follows {e['series']}"
        newest = f"[{r['newest']}]({release_link(e, r['newest'])})" if r["newest"] else "?"
        due = r["due"] if r["due"] and r["due"] != r["pinned"] else "—"
        repo = f"[{e['repository']}](https://github.com/{e['repository']})"
        lines.append(
            f"| {e['family']} | {e['name']}, {repo} | {r['pinned']} | {newest} | {due} | {status} | {e['maintainer']} |"
        )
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


def pull_request(chosen: list[dict], min_age: str | None, repository: str) -> int:
    live = [e for e in chosen if not e.get("hold")]
    rows = [r for r in survey(live, min_age) if r["due"] and r["due"] != r["pinned"]]
    if not rows:
        print("nothing is due")
        return 0
    broken = [r for r in rows if breaking(r["entry"], r["pinned"], r["due"])]
    names = ", ".join(f"{r['entry']['family']} {r['due']}" for r in broken)
    title = "Upstream updates" + (f" (breaking: {names})" if broken else "")
    body_lines = [
        "Upstream releases that are due, from each profile's `spec.upstream` (`scripts/upstream.py`).",
        "",
        "| App | Source | From | To | Release notes |",
        "|---|---|---|---|---|",
    ]
    for r in rows:
        e = r["entry"]
        mark = " **breaking**" if r in broken else ""
        body_lines.append(
            f"| {e['family']} | {e['name']} | {r['pinned']} | {r['due']}{mark} | {release_link(e, r['due'])} |"
        )
    body_lines += [
        "",
        "Each version comes with its checksum, recomputed from the release, and the patch version of the "
        "chart packaged beside the image. A profile on develop still pins its released chart; it is pointed "
        "at the new one as any chart change is (docs/releasing.md).",
        "",
        "Review: read the release notes of every breaking update, and check the app in a develop cluster.",
    ]
    owner, repo = repository.split("/", 1)
    scm = {
        "kind": "github",
        "spec": {
            "owner": owner,
            "repository": repo,
            "branch": "develop",
            "token": '{{ requiredEnv "GITHUB_TOKEN" }}',
            "username": "github-actions[bot]",
            "user": "github-actions[bot]",
            "email": "41898282+github-actions[bot]@users.noreply.github.com",
            "commitmessage": {"type": "chore", "scope": "upstream", "title": "update to upstream releases"},
        },
    }
    with tempfile.TemporaryDirectory() as tmp:
        out = pathlib.Path(tmp)
        render([r["entry"] for r in rows], out, min_age=min_age, scm=scm, title=title, body="\n".join(body_lines))
        result = subprocess.run(
            [updatecli(), "pipeline", "apply", "--config", str(out), "--disable-udash-report"],
            cwd=REPO,
            check=False,
            stdout=sys.stderr,
        )
    return result.returncode


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("mode", choices=["check", "report", "pull-request"])
    ap.add_argument("--apps", default="", help="comma-separated profile families")
    ap.add_argument("--min-age", default="7d", help="how old a release must be to be due (updatecli age)")
    ap.add_argument("--any-age", action="store_true", help="a release is due as soon as it is out")
    ap.add_argument("--issue", action="store_true", help="report: write the dashboard issue instead of printing")
    ap.add_argument("--repository", default=os.environ.get("GITHUB_REPOSITORY", "gentian-org/gentian-apps"))
    args = ap.parse_args()
    apps = {a.strip() for a in args.apps.split(",") if a.strip()} or None
    chosen = entries(apps)

    errors = [p for e in chosen for p in problems(e)]
    if apps and not chosen:
        errors.append(f"no profile of {sorted(apps)} declares spec.upstream")
    if errors:
        print("spec.upstream errors:\n", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1
    if args.mode == "check":
        print(
            f"spec.upstream: {len(chosen)} source(s) in {len({e['profile'] for e in chosen})} profile(s), each one this script can follow"
        )
        return 0
    min_age = None if args.any_age else args.min_age
    if args.mode == "report":
        text = dashboard(survey(chosen, min_age), args.min_age)
        if args.issue:
            write_issue(text)
        else:
            print(text)
        return 0
    return pull_request(chosen, min_age, args.repository)


if __name__ == "__main__":
    sys.exit(main())
