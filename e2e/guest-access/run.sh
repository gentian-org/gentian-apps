#!/usr/bin/env bash
# The end-to-end run for Nextcloud's guests: the catalog's own image, the
# profile's settings file and start hook, and the profile's entry "guests"
# standing in for the DMZ. A guest joins a Talk call and writes in its chat,
# and opens a share link and a password share. Needs docker and node.
#
#   e2e/guest-access/run.sh
#
# The container it starts is removed again; E2E_KEEP=1 leaves it to look at.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

sidecar=images/gentian-sidecar-sso-saml
# The YAML parser.
[ -d "${sidecar}/node_modules" ] || (cd "${sidecar}" && npm ci)

# The image this tree builds, images/nextcloud at its IMAGE_TAG, whatever
# develop build the profile names: the run is of this change. Built here
# unless it can be pulled.
if [ -z "${E2E_NEXTCLOUD_IMAGE:-}" ]; then
    # shellcheck disable=SC1091
    tag="$(source images/nextcloud/versions.env && echo "${IMAGE_TAG}")"
    ref="ghcr.io/gentian-org/nextcloud:${tag}"
    docker pull -q "${ref}" >/dev/null 2>&1 || images/nextcloud/build.sh
    export E2E_NEXTCLOUD_IMAGE="${ref}"
fi

node --test e2e/guest-access/nextcloud.e2e.js
