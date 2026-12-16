# Releases a catalog can follow

For the maintainers of an app that a Gentian catalog packages, or could.

A catalog pins every app it ships: a version, and a checksum that says which bytes that
version is. A program then follows your releases for it. It reads what you published,
waits a week, verifies the release and proposes the update to a person
([releasing.md](releasing.md#upstream-updates)). How well that works depends on how you
release. Everything below is ordinary good practice, and most distributions that package
your app need the same things.

The short version: **tag immutably, name assets predictably, publish checksums, flag what
is not stable, say what you still support, and publish security fixes as advisories.**

## What a catalog needs from every release

### 1. Version tags that never move

- Tag every release `v1.2.3` or `1.2.3`, with three numbers, and keep to one of the two
  forms.
- Never move or delete a published tag. A fix is a new version. A catalog pins the commit
  or the checksum behind a tag, and a tag that moved fails its build.
- Follow [semantic versioning](https://semver.org): a change that breaks an upgrade is a
  new major version. Before 1.0, treat a new minor as the breaking step, and say so in
  your README.
- Mark pre-releases as pre-releases (`1.3.0-rc.1`, and the pre-release flag of a GitHub
  release). A follower skips them only if it can tell.

### 2. A real release, with assets under stable names

- Publish a release for every tag, not the tag alone. A release carries a date, notes and
  files; a tag carries none of them.
- Name each asset the same way every time, with the version in it:
  `myapp-web-1.2.3.zip`, `myapp-1.2.3-linux-amd64.tar.gz`. A catalog names your asset
  once, as `myapp-web-{version}.zip`, and that pattern has to hold for the next release.
- Attach the build you want packaged. If the catalog has to build your app from source,
  every release costs it a toolchain; a built artifact costs it a download.
- Do not replace an asset after publishing it. Its checksum is pinned downstream.

### 3. Checksums in the release

Attach a file named `SHA256SUMS` that lists every asset, in the format of `sha256sum`:

```
3daa7c2d1f209a7eeb2527fcefa3fe31e875848fb1970d68f54edae55fe0bc9f  myapp-web-1.2.3.zip
```

In a GitHub Actions release job that is one line before the upload:

```bash
(cd dist && sha256sum -- * > SHA256SUMS)
```

A checksum file does not prove who built the release, since whoever can replace the asset
can replace the file. It does make every later change visible, and it lets a follower pin
the hash without downloading the asset itself. Proof of origin is point 7.

### 4. Images with immutable version tags

- Push every release as `registry/org/app:1.2.3`. Keep `latest` and `1` or `1.2` if you
  like, but a catalog follows the full version.
- Do not push again to a full version tag. If you rebuild `1.2.3` for a base image
  update, publish `1.2.3-1` or a new patch version. A catalog pins the digest, so a
  rebuilt tag reaches nobody who pins it, and it shows up downstream as a tag that moved.
- Keep variants in the tag's suffix and keep them stable: `1.2.3-alpine`, `1.2.3-slim`.
- Publish one multi-architecture image (`linux/amd64` and `linux/arm64`) under one tag,
  not one tag per architecture.
- Run as a non-root user and do not write to the image's file system at run time. This is
  not about following releases, but it is the first thing a platform checks.

### 5. A Helm chart, if you publish one

- Publish it to an OCI registry (`oci://ghcr.io/org/charts/app`), or to an https
  repository with an `index.yaml`.
- Give the chart its own version and raise it with every change. Set `appVersion` to the
  app version it installs.
- Reference images so that a digest can be set: `image.repository`, `image.tag`,
  `image.digest`.

### 6. Security fixes as advisories

- Keep a `SECURITY.md` that says where to report a vulnerability.
- Publish every security fix as a GitHub Security Advisory (or a CVE) with the affected
  and the fixed versions. Advisories are machine-readable and feed the
  [OSV](https://osv.dev) database. That record is the only thing that lets a catalog see
  that the version it pins is vulnerable and which release fixes it. A fix that is only
  mentioned in release notes waits for the next regular update.
- Say in the release notes that a release is a security release.

### 7. What you support, and until when

State which release lines still get fixes and when each one ends: in the README, on the
website, and if your project is listed there, on [endoflife.date](https://endoflife.date).
A catalog follows one line (`18.x`) and needs to know when to plan the move to the next.

## What makes a release verifiable

These prove where a release came from. A catalog that can verify them does not have to
trust the download.

- **Build provenance.** Build releases in CI and attach an attestation. On GitHub that is
  the `actions/attest-build-provenance` action; anyone can then check an asset with
  `gh attestation verify myapp-web-1.2.3.zip --repo org/myapp`.
- **Signatures.** Sign images and release files with [cosign](https://docs.sigstore.dev),
  keyless from your CI, and document the identity a verifier should expect: the
  repository and the workflow that signs.
- **An SBOM.** Attach a software bill of materials (SPDX or CycloneDX) to the release and
  to the image. It is what vulnerability scanners read.
- **Release notes for upgraders.** Per version: what breaks, what has to be done before or
  after the upgrade, which data migrations run. One `CHANGELOG.md` or the release's own
  notes; a catalog links them in the update it proposes.

## What helps further

- Reproducible builds: the same source gives the same bytes, so a third party can confirm
  a release.
- Pinned dependencies and base images in your own build, by digest or lock file.
- A release rhythm you announce, and deprecations announced one release ahead.

## Check your project

| Question | Yes means |
|---|---|
| Does `git ls-remote --tags` show only tags that never changed? | A pin on a tag stays valid. |
| Does every tag have a release with assets under the same name pattern? | A catalog can name your asset once. |
| Is there a `SHA256SUMS` in every release? | An update comes with its checksum. |
| Does `1.2.3` of your image still have the digest it had on release day? | A digest pin stays valid. |
| Are pre-releases flagged? | Nobody ships your release candidate. |
| Is your last security fix an advisory with a fixed version? | Catalogs learned of it the same day. |
| Can a stranger tell which versions you still fix? | Catalogs follow the right line. |
