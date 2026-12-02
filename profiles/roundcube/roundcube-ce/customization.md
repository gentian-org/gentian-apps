# Customization ladder — Roundcube (family `roundcube-ce`)

**Grade: C** · rubric score **4/8** · characterized 2026-12-01

Framework: [gentian-os/docs/guides/app-customization.md](https://github.com/gentian-org/gentian-os/blob/main/docs/guides/app-customization.md).

## Rubric

| Criterion | Score | Evidence |
|---|---|---|
| Documented config reference | 1 | `config/defaults.inc.php` in the source: every option with its default and a comment |
| Declared drop-in directories | 1 | The image's entrypoint includes every `/var/roundcube/config/*.php` after its own configuration; `charts/roundcube` mounts one file there |
| Documented plugin/addon API | 1 | Plugins with documented hooks ([Plugin API](https://github.com/roundcube/roundcubemail/wiki/Plugin-API)) |
| Plugin API versioned + deprecation policy | 0 | None stated |
| Published HTTP API with a spec | 0 | None; the browser's requests are the app's own |
| Upstream accepts patches | 1 | Active project, PR flow, GPL-3.0-or-later |
| Plugin ABI survives minor releases | 0 | Not promised |
| Test harness for plugin authors | 0 | None |

## Reachable rungs

| Rung | Available | How, here |
|---|---|---|
| **L0** Configure | yes | `spec.extraValues` → `charts/roundcube` values → the mounted configuration file (product name, session lifetime, upload limit, remote content) |
| **L1** Drop-in | **no** | the image reads further `/var/roundcube/config/*.php`, but the chart mounts one Secret there and takes no further files; declare it once the chart does |
| **L2** Companion | always | a separate app; Roundcube has no API to call, so a companion works on the mailbox itself, with its own grant |
| **L3** Extension | yes | plugins unpacked into the image at build (`images/roundcube`): RCMCardDAV and `gentian_home_contacts`, recorded in `customizations/contacts-home-plugins.yaml`. A plugin installed by Composer at start would need the internet |
| **L4** Repackage | yes | first-party chart (`charts/roundcube`, `chartOwnership: gentian-owned`) and image (`images/roundcube`): the upstream image unmodified, plus plugins |
| **L5** Patch | yes, one | `images/roundcube/patches/`: a hook in RCMCardDAV by which another plugin supplies the bearer token, recorded in `customizations/carddav-bearer-token-hook.yaml` and proposed upstream (gentian-apps#427). Roundcube itself is not patched |
| **L6** Fork | **no** | not permitted |

## Notes

Upstream publishes images (`roundcube/roundcubemail`) and no chart, so `charts/roundcube` is
first-party, as `charts/vikunja` and `charts/docmost` are.

Roundcube signs in to the mail server with the access token of the person's sign-in at the realm
(`requires.services.mail.imap.tokenSignIn`) and holds no mailbox password. It is for a cluster that
runs its own mail and a tenant with a realm of its own; elsewhere the realm has no `mailbox` scope
and refuses the sign-in.

Nobody administers Roundcube from inside: it has no administrator, so the profile has no
`hooks.provisioning`.

Contacts are the tenant's contacts home's (`integrations: contacts-store`, as the person): while
the tenant grants the contract, Roundcube shows the home's address books in place of its own, read
and written with a token exchanged for the person at the page. RCMCardDAV keeps a copy of the
contacts in Roundcube's database; no credential of the home is stored.

Remote content of a message is loaded by the person's browser when they ask for it, message by
message; the pod fetches none and has no egress.
