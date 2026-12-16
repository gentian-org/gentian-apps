#!/usr/bin/env bash
# Build the Gentian Nextcloud image locally.
#
# One image, not four bundle editions — every optional app is staged disabled in
# custom_apps and enabled per tenant. See the Dockerfile header.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
source "${ROOT}/versions.env"

REGISTRY="${REGISTRY:-ghcr.io}"

# Every key of versions.env, as a build argument: what CI's image action does.
BUILD_ARGS=()
while IFS= read -r pair; do
  BUILD_ARGS+=(--build-arg "${pair}")
done < <(grep -E '^[A-Za-z_][A-Za-z0-9_]*=' "${ROOT}/versions.env")

build_image() {
  local image="${REGISTRY}/gentian-org/nextcloud:${IMAGE_TAG}"

  echo "Building [${image}]..."
  docker build \
    "${BUILD_ARGS[@]}" \
    -t "${image}" \
    "${ROOT}"

  echo "Built ${image}"
}

build_image
