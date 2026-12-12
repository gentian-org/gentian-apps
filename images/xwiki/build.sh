#!/usr/bin/env bash
# Build the Gentian XWiki bundle image locally.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
source "${ROOT}/versions.env"

REGISTRY="${REGISTRY:-ghcr.io}"
IMAGE="${REGISTRY}/gentian-org/xwiki:${IMAGE_TAG}"

# Every key of versions.env, as a build argument: what CI's image action does.
BUILD_ARGS=()
while IFS= read -r pair; do
  BUILD_ARGS+=(--build-arg "${pair}")
done < <(grep -E '^[A-Za-z_][A-Za-z0-9_]*=' "${ROOT}/versions.env")

docker build \
  "${BUILD_ARGS[@]}" \
  -t "${IMAGE}" \
  "${ROOT}"

echo "Built ${IMAGE}"
