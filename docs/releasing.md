# Branches, artifacts and releases

## Branches

| Branch | What it is | Who writes to it |
|--------|------------|------------------|
| `develop` | Where work lands. | Everybody, by pull request or push. |
| `main` | What is released. It moves only when a tested `develop` is merged into it, and a release is a tag on it. | The release, nobody else. |
| `v05` | The branch the new architecture was built on. **Frozen**: it was merged into `develop` and stays only because documents and open work refer to it. | Nobody. |

## What CI publishes from where

Every check runs on every branch and every pull request: profile and bundle validation, the
catalog build, chart lint and packaging, image builds. What differs is what is pushed.

| | `main` | `develop` | any other branch, any pull request |
|---|---|---|---|
| Image | `IMAGE_TAG` from its `images/<dir>/versions.env`, and the commit sha | `develop-<sha7>` only | built, not pushed |
| Chart | the version in `Chart.yaml` | `<version>-develop.<sha7>`, immutable, and `<version>-develop`, moving, its `appVersion` naming the immutable one | packaged or linted, not pushed |
| Upstream chart (`charts/<name>/UPSTREAM`) | upstream's `.tgz` at upstream's version, unchanged, signed; once per version | the same, from either branch | downloaded and checked, not pushed |
| Catalog | `https://gentian-org.github.io/gentian-apps/` | `https://gentian-org.github.io/gentian-apps/develop/` | built and checked, not published |

`<sha7>` is the first seven characters of the commit. A develop name can never be a release's
name, so a build of `develop` cannot overwrite anything a released catalog pins. The naming is
[gentian-ui](https://github.com/gentian-org/gentian-ui)'s.

The sign-in sidecar (`images/gentian-sidecar-sso-saml`) has no chart: the platform runs it, and
names the build it runs. gentian-os is pointed at a new build of it the same way a profile is
pointed at a new chart, in a commit there.

**A profile pins a chart by version, and a profile on `develop` pins a released one.** A chart
changed on `develop` is therefore not what a develop cluster installs until either the profile
is pointed, in a later commit, at the `<version>-develop.<sha7>` that CI published for the chart
change, or the change is released from `main` under its plain version. A profile must be back on
a plain version before `develop` is merged into `main`: a released catalog names released
charts only.

**An image built here is named the same way.** A profile on `develop` names an image from
`images/<name>` by the `develop-<sha7>` CI published for it, since that is the only name a develop
build has; the `IMAGE_TAG` in `versions.env` is published by the release. Before `develop` is
merged into `main` the profile goes back to `IMAGE_TAG`. `scripts/validate-image-tags.py` holds
both: on `develop` the develop build must be in the registry, and with `--released` (a pull
request into `main`, or `main`) only `IMAGE_TAG` is accepted. The end-to-end runs use the image
the tree builds, whatever the profile names.

On `develop` a profile may also still name the `IMAGE_TAG` of the last release, as `main`'s
`versions.env` states it, the way it still names a released chart. An update of what an image
is built from moves `IMAGE_TAG` before any build of it exists; develop clusters run the released
image until the profile is pointed at the develop build, and `--released` holds the release to
the new `IMAGE_TAG`.

**A profile's version moves with its bundle, and a release carries no development number.** This
is the next-dev model (gentian-os `docs/guides/deployment.md` §5.5): on `develop` a build's
`spec.version` carries a `-dev` suffix, `0.5.1-dev`, and is bumped whenever the published bundle
changes; the release from `main` sets the bare number. CI holds both:
`scripts/validate-profile-versions.py` compares the bundles with the base branch, and on `main`
refuses `-dev` versions and `-develop.<sha7>` charts alike.

## Where a version is written

Once, in the image's `images/<dir>/versions.env`:
- Every key there is passed to the build as a build argument, and the Dockerfile gives its
  `ARG`s no default.
- `IMAGE_TAG` is the tag a release publishes.
- A chart packaged beside its image (the Crafting Apps, MailCraft, VectorCraft, Super
  Productivity, Roundcube, Uno Calculator, the git-modules sidecar) names no tag in
  `values.yaml` and no `appVersion` in `Chart.yaml`. CI writes both when it packages the
  chart: `IMAGE_TAG` in a release, and on `develop` that commit's `develop-<sha7>`.
- A profile that names an image built here names it by tag, and
  `scripts/validate-image-tags.py` holds that tag to `IMAGE_TAG` (see above). The same script
  refuses an image built without a `versions.env`, and a chart that states its own tag or
  `appVersion`.

So an upstream update changes the `versions.env` and, where a profile names the image, that
profile's tag.

## Upstream updates

A profile's `spec.upstream` says where each of its sources is released, where the version is
pinned and how a release is verified. `scripts/upstream.py` reads it and runs
[updatecli](https://www.updatecli.io) with it, from `.github/workflows/upstream.yaml`:

| When | What |
|---|---|
| every day | The dashboard issue **Upstream** (label `upstream-update`): per source, the version pinned, the newest release, the newest one that is due, whether it is held, whether upstream moved the pinned tag, and when the pinned release line ends, for the products [endoflife.date](https://endoflife.date) lists (`END_OF_LIFE` in the script names them). |
| the 1st of every month | One pull request into `develop`, from the branch `upstream/updates`, with every update that is due. A release is due once it is seven days old. |
| every night | Security findings in what is pinned, and a pull request at once for a release that fixes one: [Security updates](#security-updates). |
| by hand | Either of the two, now. |

An entry is three independent answers, and the script has one piece per answer. A new app
combines pieces that exist; a new channel adds one piece.

| Answer | Field | Pieces |
|---|---|---|
| Where releases are listed | `source` | `github-releases`, `github-tags`, `oci`, `helm` (a chart in a Helm repository; its pin is `charts/<name>/UPSTREAM`), `maven` (an artifact in a Maven repository, named in the annotation `gentianos.io/upstream-maven`, [app-profile-guide.md §4.8](app-profile-guide.md#48-say-where-it-comes-from-upstream)) |
| Where the catalog pins it | `versionFile`, `key` | a variable of an env file; a dotted path in a YAML file such as a chart's `values.yaml`. The value is a bare version (`0.18.1`), a tag (`8.1.11-alpine`) or an image reference (`repository:tag@sha256:…`). |
| How a release is verified | `checksum`, `checksumKey` | `upstream-checksum-file` and `sha256-of-asset` for a release asset, a chart or a Maven artifact, `commit` for a tag, `digest` for an image |

An image tag keeps its flavor: a pin of `1.7.7-apache-nonroot` follows only tags that end in
`-apache-nonroot`, and `v20.1.0` only tags that start with `v`.

The pull request sets, per source, the version and its checksum, read from upstream. From
those it derives:
- `IMAGE_TAG` of the image the version file builds. It starts with the version of the app the
  image is of: when that moved, the tag takes the new version and its build counter starts
  over (`1.7.7-2` → `1.7.8-1`); when something else in the image moved, the counter goes up
  (`1.7.7-1` → `1.7.7-2`).
- the patch version of every chart that is packaged beside a changed image or whose values
  changed.
- a profile's own copy of a moved upstream image, such as a Job that runs the app's image, and
  then the profile's `spec.version`, as for a pin written in the profile itself.
  `upstream.py check` refuses a copy that is not the pin, tag and digest.

Sources that are one release seen twice move together or not at all: the tag an image is
built from and the upstream image it is put on, for instance. They are the entries of one
version file whose version `IMAGE_TAG` starts with.

An update that breaks by the source's `scheme` is named in the title: a new major, and with
`semver-0` also a new 0.x minor. A profile on a release line that is a branch (`gentianos.io/upstream-line`, Odoo) is shown a
newer line as breaking and never moved. A source with a `hold` is reported with its reason and never
updated. The workflow pushes and opens the pull request as the GitHub App
`gentian-upstream-updates` (variable `UPSTREAM_APP_ID`, secret `UPSTREAM_APP_PRIVATE_KEY`), so
Apps CI runs on it as on any pull request. A profile on `develop` keeps pinning its released chart and the
released `IMAGE_TAG` until the update is merged; then `.github/workflows/upstream-builds.yaml` points it at
the builds (below).

Once Apps CI has published the builds of a merged update, from `upstream/updates` or
`upstream/security`, `scripts/upstream.py builds` points every profile that names a chart the
update changed, or an image built from a `versions.env` it changed, at that commit's builds: the
chart at `<version>-develop.<sha7>`, the image at `develop-<sha7>`, and the profile's
`spec.version` at the next `-dev` number. It checks that the registry holds each build first,
and leaves a profile already on the build of a later commit. The pull request comes from the
branch `upstream/builds`, opened by the same GitHub App. By hand, for any commit of `develop`:

```bash
gh workflow run upstream-builds.yaml -f commit=<sha>
python3 scripts/upstream.py builds --commit <sha>    # locally: prints what it would change
```

As for any develop build, the profile goes back to the released chart and `IMAGE_TAG` before
`develop` is merged into `main`.

The dashboard marks a source whose pinned tag upstream has moved: the checksum upstream
gives for the pinned version is no longer the pinned one. For an image that is a rebuild of
the same version; for a commit or an asset it means the release was replaced, and the build
fails until a person has looked.

To run it by hand, ahead of a release for instance, use **Actions → Upstream → Run workflow**,
or:

```bash
gh workflow run upstream.yaml -f mode=pull-request                     # every app
gh workflow run upstream.yaml -f mode=pull-request -f apps=wordcraft   # some apps
gh workflow run upstream.yaml -f mode=report                           # the dashboard only
```

A pull request started by hand takes a release as soon as it is out: a person chose to run it.
Locally, with updatecli on `PATH` and `GITHUB_TOKEN` set:

```bash
python3 scripts/upstream.py report                    # prints the dashboard
python3 scripts/upstream.py apply --apps roundcube    # writes what is due into the working tree
```

### Security updates

Every night `.github/workflows/upstream-security.yaml` runs `scripts/upstream.py security`: what
is known to be wrong, at HIGH or CRITICAL, with each release the catalog pins.

| Source | Findings | Fixed by |
|---|---|---|
| `oci` | [Trivy](https://trivy.dev)'s scan of the pinned image, by digest | upstream's newest release in the source's `series` when its scan no longer has the finding; a rebuild of the pinned tag (same version, new digest) the same way |
| `github-releases`, `github-tags` | the repository's published security advisories whose version range holds the pinned version | upstream's newest release in the `series` when it is outside every range |

Every finding is a code scanning alert in the repository's Security tab, tool `upstream`, at
the line of the pin on `develop`; it says what carries it, and what fixes it or that nothing
does yet. An alert closes when a later run no longer finds it.

A finding that a release fixes opens a pull request at once, whatever the release's age, from
the branch `upstream/security`, with the same follow-up changes and as the same GitHub App as
the monthly one. A source with a `hold`, and one that moves together with another source not at
the same version yet, are reported and never moved. A run that finds the open pull request
already holding the same change does not push it again, so its checks and reviews stay.

By hand, for some apps or all:

```bash
gh workflow run upstream-security.yaml -f apps=roundcube
```

Locally, with updatecli and Trivy on `PATH` (or `UPDATECLI`, `TRIVY`) and `GITHUB_TOKEN` set:

```bash
python3 scripts/upstream.py security --apps roundcube              # prints the findings per source
python3 scripts/upstream.py security --apps roundcube --apply      # writes the releases that fix one
python3 scripts/upstream.py security --sarif findings.sarif        # the alerts, as uploaded
```

## Two catalogs, one site

GitHub Pages gives a repository one site, and a deployment replaces all of it. Each deployment
therefore carries both catalogs: the branch that was pushed is built at that commit, the other
at its head. A push to `develop` additionally compares the root it built from `main` with what is
being served, file by file, and stops if anything differs — the released catalog changes when
`main` does and at no other time.

The `github-pages` environment must allow both `main` and `develop` to deploy (Settings →
Environments → github-pages → Deployment branches and tags). Where it does not, the run says so
and publishes nothing rather than failing.

Until this workflow is on `main` as well, a push to `main` publishes the root alone and the
develop catalog is gone until the next push to `develop`.

A catalog is relocatable: nothing in it names its own address. A cluster reads
`<address>/index.yaml` and `<address>/profiles/<name>.yaml`, and admits a bundle by the digest
the index states, so the same files serve from either path.

## Releases

**A platform release is one tag, `vX.Y.Z`, on gentian-os, gentian-ui and gentian-apps.** The three
tags mark what was tested together: that platform, those UIs, this catalog. In this repository
the tag goes on the `main` commit the catalog was published from. Nothing is built from the
tag — `main` already published the artifacts — so the workflow has no tag trigger.

The catalog may move between platform releases: an app is added or updated on `main` without a
new platform. So a newer catalog has to stay readable by an older platform, and the rule that
keeps it so has two halves:

- **A platform refuses what it does not know.** A bundle holding an object of a kind or a name
  the platform does not allow is refused whole, never installed in part
  ([profile-bundles.md](profile-bundles.md)).
- **A new bundle feature lands on the platform first.** It may be used in a profile on `main`
  only once a released platform reads it; until then it lives on `develop`, which is what
  development clusters read.
