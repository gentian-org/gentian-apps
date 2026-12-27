# Gentian Open WebUI image: upstream's slim image with the patches in patches/
# applied to its backend. The frontend, the Python environment and everything
# else in the image are upstream's, unchanged.
#
# Why: Open WebUI lists a person's Tether connections with a SCAN of its
# cache on every model list. An app's user on the shared cache is refused
# SCAN, which names every tenant's keys, so no model was listed
# (gentian-apps#577). The patch is reported upstream; this image carries it
# until a release does.
#
# And: before it hands a page to the web loader, Open WebUI asks the page
# itself what it holds. A tenant's app has no way out of its own, so with the
# page bridge as its loader every page waited 30 to 60 seconds for that
# question to fail. With an external loader set it is no longer asked
# (gentian-apps#602).
#
# Every key of versions.env is passed as a build argument (CI's image
# action), and no ARG here has a default: a version is written in
# versions.env and nowhere else.

ARG OPEN_WEBUI_IMAGE

FROM ${OPEN_WEBUI_IMAGE} AS upstream

# The patched files are the same on every platform, so this stage runs on the
# builder's own and needs no emulation for another.
FROM --platform=$BUILDPLATFORM docker.io/library/debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS patched
RUN apt-get update \
 && apt-get install -y --no-install-recommends patch \
 && rm -rf /var/lib/apt/lists/*
COPY --from=upstream /app/backend/open_webui /src/backend/open_webui
COPY patches /patches
# The series in order, on upstream's repository layout. A patch that does not
# apply exactly fails the build, which is what makes a version bump
# re-validate every patch. Only the files a patch changed go to /out.
RUN set -eu; cd /src; touch /stamp; sleep 1; \
    while read -r p; do \
      [ -n "$p" ] || continue; \
      patch -p1 --fuzz=0 --no-backup-if-mismatch < "/patches/$p"; \
    done < /patches/series; \
    mkdir /out; \
    find backend -type f -newer /stamp -exec cp --parents {} /out/ \; ; \
    test -n "$(find /out -type f)"; \
    chmod -R a+rX,go-w /out

FROM ${OPEN_WEBUI_IMAGE}
COPY --from=patched /out/backend/ /app/backend/
LABEL org.opencontainers.image.title="Open WebUI" \
      org.opencontainers.image.description="Open WebUI with the Gentian patch series on its backend" \
      org.opencontainers.image.source="https://github.com/gentian-org/gentian-apps"
