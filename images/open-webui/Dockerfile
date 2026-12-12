# Gentian Open WebUI image: the upstream slim image with its frontend rebuilt
# from the same release plus the patches in patches/. The backend, its Python
# environment and everything else in the image are upstream's, unchanged.
#
# Why: after a sign-out, Open WebUI kept the token the server had revoked and
# either stopped on "invalid token" or bounced between / and /auth until the
# page froze (gentian-apps#306). The patch belongs upstream; this image carries
# it until a release does.
#
# Every key of versions.env is passed as a build argument (CI's image action,
# or build.sh locally), and no ARG here has a default: a version is written
# in versions.env and nowhere else.
# OPEN_WEBUI_IMAGE, the runtime stage, is the same release's slim image by
# digest.

ARG OPEN_WEBUI_VERSION
ARG OPEN_WEBUI_COMMIT
ARG OPEN_WEBUI_IMAGE

# Stage 1: the frontend, built the way upstream's Dockerfile builds it.
FROM --platform=$BUILDPLATFORM docker.io/library/node:24-alpine3.20@sha256:8fe019e0d57dbdce5f5c27c0b63d2775cf34b00e3755a7dea969802d7e0c2b25 AS build
ARG OPEN_WEBUI_VERSION
ARG OPEN_WEBUI_COMMIT
WORKDIR /app
RUN apk add --no-cache git
RUN git clone --depth 1 --branch "v${OPEN_WEBUI_VERSION}" https://github.com/open-webui/open-webui.git . \
    && test "$(git rev-parse HEAD)" = "${OPEN_WEBUI_COMMIT}"
# Without onnxruntime-node's CUDA provider: its install script downloads the
# GPU binaries from the onnxruntime releases, which answer 404 for the version
# this release pins, and a frontend build runs no model.
RUN npm ci --force --onnxruntime-node-install-cuda=skip
COPY patches /patches
# The series in order; a patch that does not apply fails the build, which is
# what makes a version bump re-validate every patch.
RUN set -eu; while read -r patch; do \
      [ -n "$patch" ] || continue; \
      git apply --verbose "/patches/$patch"; \
    done < /patches/series
ENV APP_BUILD_HASH=${OPEN_WEBUI_COMMIT}
RUN npm run build

# Stage 2: upstream's image, with the rebuilt frontend in place of its own.
FROM ${OPEN_WEBUI_IMAGE}
RUN rm -rf /app/build
COPY --from=build /app/build /app/build
