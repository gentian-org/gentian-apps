#!/usr/bin/env python3
"""Check that every image a profile names exists, and that an image built here
is asked for at the tag this repository builds.

Each images/<name>/versions.env pins an IMAGE_TAG, and CI pushes
ghcr.io/gentian-org/<name>:$IMAGE_TAG. A profile naming any other tag either
pulls a stale image or fails to pull at all — and a stale one is worse, because
everything reports healthy while the container is simply the wrong build. That
is what happened to Nextcloud: collapsing four bundle images into one left the
profile asking for the old "33.0.6-base-gentian5", so no addon could be enabled.
And a profile renamed to its edition (xwiki -> xwiki-ce) asked for
ghcr.io/gentian-org/xwiki-ce, which nothing builds.

Where a profile names images:

  spec.package.extraValues, spec.extensions[].extraValues
      any `image` value, at any depth: a full reference as a string, or a map
      in one of the shapes charts use — {name, tag} (name is the full
      reference: XWiki), {repository, tag} (repository carries the registry),
      {registry, repository, tag}. A map that leaves the repository to the
      chart ({tag: ...} alone: Open WebUI) is completed from the chart's own
      values.yaml at the same path.
  anywhere else in spec (hooks, provisioning Jobs, ...)
      any `image` string. spec.expose[].tile.image is a picture, not an image.

What is checked:

  one place for a version     every image CI builds is built from an
      images/<dir>/versions.env with IMAGE_TAG, every versions.env is built
      from, and a chart packaged beside its image (pin-image-tag) names no tag
      and no appVersion of its own: CI writes both from the versions.env.

  ghcr.io/gentian-org/<name>   CI must build <name> (a ref in
      .github/workflows/apps-ci.yaml). If images/<name>/versions.env pins an
      IMAGE_TAG, the tag must be it -- or, on develop, a develop-<sha7> build
      or the IMAGE_TAG of the last release (main's versions.env) -- and on
      develop the registry must hold it: IMAGE_TAG is there only once a
      release has published it. Otherwise the registry must hold the tag.

A build of develop publishes an image only as develop-<sha7>; its IMAGE_TAG is
published by the release from main (docs/releasing.md). A develop profile
asking for IMAGE_TAG therefore asked for an image nobody could pull until the
next release: Nextcloud's 33.0.6-gentian7 sat in ImagePullBackOff, and its
Helm install with it. So on develop a profile names the develop build, as it
names a chart's -develop.<sha7>; --released (a pull request into main, or main
itself) refuses a develop tag and asks for IMAGE_TAG again.

An update of what an image is built from moves IMAGE_TAG in the same commit,
before any build of it exists. So on develop a profile may also still name the
image the last release published, as it still names a released chart: develop
clusters run that one until the profile is pointed at the develop build, and
--released holds the release to the new IMAGE_TAG.
  any other image              the registry must hold a manifest for it, asked
      anonymously as a cluster without pull secrets would. Docker Hub, which
      answers an unknown repository with 401, is asked through its own API.

A definite "not there" fails. A registry that cannot be reached, rate-limits,
or wants credentials before it says anything is a warning: an outage must not
fail a pull request, and a private registry cannot be checked without its
credentials. VALIDATE_OFFLINE=1 skips the network.
"""

from __future__ import annotations

import argparse
import pathlib
import re
import subprocess
import sys

import yaml

from _artefacts import FOUND, MISSING, OFFLINE, chart_uses, helm_chart_values, image_exists, parse_image

REPO = pathlib.Path(__file__).resolve().parent.parent
OWN = "ghcr.io/gentian-org/"
WORKFLOW = REPO / ".github/workflows/apps-ci.yaml"
DEVELOP = re.compile(r"^develop-[0-9a-f]{7}$")


def built_tags() -> dict[str, str]:
    """image name -> IMAGE_TAG, for every images/<name>/versions.env."""
    tags: dict[str, str] = {}
    for env in REPO.glob("images/*/versions.env"):
        for line in env.read_text().splitlines():
            line = line.strip()
            if line.startswith("IMAGE_TAG="):
                tags[env.parent.name] = line.split("=", 1)[1].strip().strip("\"'")
    return tags


def released_tags(ref: str) -> dict[str, str]:
    """image name -> IMAGE_TAG as the last release states it, read from ref
    (main). Empty when git or the ref is not there: no tag is then accepted
    for being released."""
    tags: dict[str, str] = {}
    for env in REPO.glob("images/*/versions.env"):
        shown = subprocess.run(
            ["git", "-C", str(REPO), "show", f"{ref}:{env.relative_to(REPO)}"],
            capture_output=True,
            text=True,
            check=False,
        )
        if shown.returncode == 0:
            found = re.search(r"^IMAGE_TAG=(\S+)", shown.stdout, re.M)
            if found:
                tags[env.parent.name] = found.group(1).strip("\"'")
    return tags


MATRIX = re.compile(r"\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}")


def image_builds() -> list[tuple[str, str, str]]:
    """(job, image name, versions file or "") for every image CI builds.

    A step of the image action names the image and its versions.env; a
    `${{ matrix.<key> }}` in either is expanded over the job's matrix. A step
    that gives refs by hand instead is listed with no versions file.
    """
    workflow = yaml.safe_load(WORKFLOW.read_text()) or {}
    builds: list[tuple[str, str, str]] = []
    for job_name, job in (workflow.get("jobs") or {}).items():
        matrix = ((job.get("strategy") or {}).get("matrix") or {}) if isinstance(job, dict) else {}
        for step in job.get("steps") or [] if isinstance(job, dict) else []:
            if step.get("uses") != "./.github/actions/image":
                continue
            given = step.get("with") or {}
            name, versions = str(given.get("name") or ""), str(given.get("versions") or "")
            if not versions:
                for ref in str(given.get("refs") or "").split():
                    m = re.search(r"\$\{\{\s*env\.IMAGE_ORG\s*\}\}/([a-z0-9][a-z0-9._/-]*):", ref)
                    if m:
                        builds.append((job_name, m.group(1), ""))
                continue
            keys = set(MATRIX.findall(name + versions))
            values = [dict(zip(keys, combo)) for combo in _product([matrix.get(k) or [] for k in keys])]
            for v in values:
                expand = lambda text: MATRIX.sub(lambda m: str(v[m.group(1)]), text)  # noqa: E731
                builds.append((job_name, expand(name), expand(versions)))
    return builds


def _product(lists: list[list]) -> list[tuple]:
    out: list[tuple] = [()]
    for values in lists:
        out = [prefix + (value,) for prefix in out for value in values]
    return out


def images_ci_builds() -> set[str]:
    """Every <name> CI pushes as ${REGISTRY}/${IMAGE_ORG}/<name>:<tag>."""
    return {name for _, name, _ in image_builds()}


def one_place_errors() -> list[str]:
    """Where an image's version could be written twice (gentian-apps#448).

    Every image CI builds is built from an images/<dir>/versions.env that
    sets IMAGE_TAG, and every versions.env is built from. A chart packaged
    beside the image takes its tag and appVersion from it, so its values.yaml
    names no tag and its Chart.yaml no appVersion.
    """
    errors: list[str] = []
    used: set[str] = set()
    for job, name, versions in image_builds():
        if not versions:
            errors.append(
                f"{WORKFLOW.relative_to(REPO)}: job {job} builds {OWN}{name} with refs given by hand; "
                f"give the image action `name` and `versions` (an images/<dir>/versions.env with IMAGE_TAG)"
            )
            continue
        path = REPO / versions
        used.add(versions)
        if not path.is_file():
            errors.append(
                f"{WORKFLOW.relative_to(REPO)}: job {job} builds {name} from {versions}, which does not exist"
            )
        elif not re.search(r"^IMAGE_TAG=\S", path.read_text(), re.M):
            errors.append(f"{versions} sets no IMAGE_TAG, the tag {name} is published under")
    for env in sorted(REPO.glob("images/*/versions.env")):
        rel = str(env.relative_to(REPO))
        if rel not in used:
            errors.append(f"{rel}: no job of {WORKFLOW.relative_to(REPO)} builds an image from it")

    workflow = yaml.safe_load(WORKFLOW.read_text()) or {}
    for job_name, job in (workflow.get("jobs") or {}).items():
        matrix = ((job.get("strategy") or {}).get("matrix") or {}) if isinstance(job, dict) else {}
        for step in job.get("steps") or [] if isinstance(job, dict) else []:
            given = step.get("with") or {}
            if step.get("uses") != "./.github/actions/chart" or not given.get("pin-image-tag"):
                continue
            keys = set(MATRIX.findall(str(given.get("dir") or "")))
            for combo in _product([matrix.get(k) or [] for k in keys]):
                v = dict(zip(keys, combo))
                chart = REPO / MATRIX.sub(lambda m: str(v[m.group(1)]), str(given["dir"]))
                values = (chart / "values.yaml").read_text() if (chart / "values.yaml").exists() else ""
                for line in re.findall(r"^\s*tag:\s*(\S.*)$", values, re.M):
                    if line.split("#")[0].strip() not in ('""', "''"):
                        errors.append(
                            f"{chart.relative_to(REPO)}/values.yaml names tag {line.strip()}; CI writes the "
                            f'image\'s tag from its versions.env, so the chart names none (tag: "")'
                        )
                meta = yaml.safe_load((chart / "Chart.yaml").read_text()) or {}
                if "appVersion" in meta:
                    errors.append(
                        f"{chart.relative_to(REPO)}/Chart.yaml states appVersion {meta['appVersion']!r}; CI sets it "
                        f"from the image's versions.env when it packages the chart"
                    )
    return errors


def local_chart_values(name: str) -> dict | None:
    for pattern in ("charts/*/Chart.yaml", "images/*/chart/Chart.yaml", "apps/*/chart/Chart.yaml"):
        for path in REPO.glob(pattern):
            if (yaml.safe_load(path.read_text()) or {}).get("name") == name:
                values = path.parent / "values.yaml"
                return (yaml.safe_load(values.read_text()) or {}) if values.exists() else None
    return None


def compose(image: dict) -> str | None:
    """A full reference from a chart-style image map, or None if it has none."""
    tag = image.get("tag")
    digest = image.get("digest")
    if image.get("name"):
        base = str(image["name"])
    elif image.get("repository"):
        base = str(image["repository"])
        registry = str(image.get("registry") or "")
        if registry and not base.startswith(registry.rstrip("/") + "/"):
            base = f"{registry.rstrip('/')}/{base}"
    else:
        return None
    if digest:
        return f"{base}@{digest}"
    if tag in (None, ""):
        return None
    return f"{base}:{tag}"


def at_path(tree, path: list[str]):
    for key in path:
        if not isinstance(tree, dict) or key not in tree:
            return None
        tree = tree[key]
    return tree


def values_images(values, path: list[str], defaults_for):
    """(where, reference or None, why) for every image in a values tree."""
    if isinstance(values, dict):
        for key, value in values.items():
            here = path + [str(key)]
            if key == "image" and isinstance(value, str):
                yield ".".join(here), value, ""
            elif key == "image" and isinstance(value, dict):
                ref = compose(value)
                if ref is None and not (value.get("name") or value.get("repository")):
                    default = at_path(defaults_for(), here)
                    if isinstance(default, dict):
                        ref = compose({**default, **value})
                yield ".".join(here), ref, "the chart chooses the repository or tag" if ref is None else ""
            else:
                yield from values_images(value, here, defaults_for)
    elif isinstance(values, list):
        for i, value in enumerate(values):
            yield from values_images(value, path + [str(i)], defaults_for)


def other_images(node, path: list[str]):
    """`image` strings outside the chart values, skipping tiles."""
    if isinstance(node, dict):
        for key, value in node.items():
            if key == "tile":
                continue
            here = path + [str(key)]
            if key == "image" and isinstance(value, str):
                yield ".".join(here), value
            else:
                yield from other_images(value, here)
    elif isinstance(node, list):
        for i, value in enumerate(node):
            yield from other_images(value, path + [f"[{i}]"])


def profile_images(spec: dict):
    for where, chart, extra in chart_uses(spec):
        prefix = where.rsplit(".chart", 1)[0] + ".extraValues"
        cache: dict = {}

        def defaults_for(chart=chart, cache=cache):
            if "v" not in cache:
                name = str(chart.get("name") or "")
                repo = str(chart.get("repository") or "").rstrip("/")
                cache["v"] = (local_chart_values(name) if repo == "oci://ghcr.io/gentian-org/charts" else None) or (
                    helm_chart_values(repo, name, str(chart.get("version") or "")) or {}
                )
            return cache["v"]

        for sub, ref, why in values_images(extra, [], defaults_for):
            yield f"{prefix}.{sub}", ref, why
    rest = {k: v for k, v in spec.items() if k not in ("package", "extensions")}
    rest["package"] = {k: v for k, v in (spec.get("package") or {}).items() if k != "extraValues"}
    rest["extensions"] = [
        {k: v for k, v in e.items() if k != "extraValues"} if isinstance(e, dict) else e
        for e in spec.get("extensions") or []
    ]
    for where, ref in other_images(rest, ["spec"]):
        yield where, ref, ""


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--released", action="store_true", help="refuse develop builds: a release names IMAGE_TAG")
    ap.add_argument(
        "--release-ref",
        default="origin/main",
        help="git ref of the last release, whose IMAGE_TAG a develop profile may still name (default origin/main)",
    )
    args = ap.parse_args()
    tags = built_tags()
    released = {} if args.released else released_tags(args.release_ref)
    built = images_ci_builds()
    errors: list[str] = one_place_errors()
    warnings: list[str] = []
    checked = 0
    seen: dict[str, object] = {}

    for path in sorted(REPO.glob("profiles/**/profile.yaml")):
        doc = yaml.safe_load(path.read_text()) or {}
        rel = path.relative_to(REPO)
        for where, ref_text, why in profile_images(doc.get("spec") or {}):
            at = f"{rel}: {where}"
            if ref_text is None:
                warnings.append(f"{at}: not checked, {why}")
                continue
            ref = parse_image(ref_text)
            if ref is None:
                warnings.append(f"{at}: not checked, {ref_text!r} is filled in at install time")
                continue
            checked += 1
            full = f"{ref.registry}/{ref.repository}"

            if full.startswith(OWN):
                name = full[len(OWN) :]
                if name not in built:
                    errors.append(
                        f"{at} asks for {ref_text}, but CI builds no image {OWN}{name}. "
                        f"Built: {', '.join(sorted(built))}"
                    )
                    continue
                if name in tags:
                    if DEVELOP.match(ref.reference or "") and args.released:
                        errors.append(
                            f"{at} asks for {ref_text}, a develop build; a released profile names "
                            f"IMAGE_TAG={tags[name]} from images/{name}/versions.env"
                        )
                        continue
                    if not DEVELOP.match(ref.reference or ""):
                        if ref.reference != tags[name] and ref.reference != released.get(name):
                            errors.append(
                                f"{at} asks for {ref_text}, but images/{name}/versions.env builds "
                                f"IMAGE_TAG={tags[name]}"
                                + (f" and the last release {released[name]}" if name in released else "")
                                + ". The tenant would run a different build than the one this repo produces."
                            )
                            continue
                        if args.released:
                            # The release publishes IMAGE_TAG, after this check.
                            continue
                    # A develop build, or IMAGE_TAG on develop: the registry has
                    # to hold it, since a develop build publishes only
                    # develop-<sha7> and IMAGE_TAG waits for the release.

            key = f"{full}:{ref.reference}"
            if key not in seen:
                seen[key] = image_exists(ref, owned=full.startswith(OWN))
            answer = seen[key]
            if answer.state == MISSING:
                hint = ""
                if full.startswith(OWN) and not DEVELOP.match(ref.reference or ""):
                    hint = (
                        f"; a develop build publishes only develop-<sha7>, so on develop name the "
                        f"develop build of images/{full[len(OWN) :]}"
                    )
                errors.append(f"{at} asks for {ref_text}, which does not exist: {answer.detail}{hint}")
            elif answer.state != FOUND:
                warnings.append(f"{at}: could not confirm {ref_text}: {answer.detail}")

    for warning in warnings:
        print(f"::warning::{warning}" if not OFFLINE else f"warning: {warning}")
    if errors:
        print("Image reference errors:\n")
        for err in errors:
            print(f"  - {err}")
        return 1

    print(
        f"Checked {checked} image reference(s): every one exists, and every image built here is "
        f"asked for at the tag it is built with or at a develop build"
        + (f" ({len(warnings)} not confirmed, see warnings)" if warnings else "")
        + "."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
