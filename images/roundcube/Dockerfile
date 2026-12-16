# Roundcube with the address book of the tenant's contacts home.
#
# The official roundcube/roundcubemail image, unmodified, plus two plugins
# unpacked into Roundcube's source at build, so that nothing is fetched when
# the container starts:
#
#   carddav                 RCMCardDAV, the pinned release, with one patch
#                           (patches/): a hook by which another plugin
#                           supplies the bearer token. Proposed upstream
#                           (gentian-apps#427); the patch goes when a release
#                           carries it.
#   gentian_home_contacts   ours: answers that hook with a token for the
#                           contacts home, exchanged for the token of the
#                           person at the page.
#
# Both are in the image and off until Roundcube's configuration names them
# (charts/roundcube does, while the tenant grants a contacts home).

ARG ROUNDCUBE_IMAGE

# The build is the same files on every platform, so this stage runs on the
# builder's own and needs no emulation for another.
FROM --platform=$BUILDPLATFORM docker.io/library/debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS plugins
ARG CARDDAV_VERSION
ARG CARDDAV_SHA256
RUN apt-get update \
 && apt-get install -y --no-install-recommends patch \
 && rm -rf /var/lib/apt/lists/*
ADD --checksum=sha256:${CARDDAV_SHA256} \
    https://github.com/mstilkerich/rcmcarddav/releases/download/v${CARDDAV_VERSION}/carddav-v${CARDDAV_VERSION}.tar.gz /tmp/carddav.tar.gz
COPY patches /patches
RUN mkdir /plugins \
 && tar -xzf /tmp/carddav.tar.gz -C /plugins \
 && test -f /plugins/carddav/carddav.php \
 && for p in /patches/*.patch; do patch -d /plugins/carddav -p1 --fuzz=0 < "$p"; done
COPY plugins/gentian_home_contacts /plugins/gentian_home_contacts
COPY carddav.config.inc.php /plugins/carddav/config.inc.php
RUN chmod -R a+rX,go-w /plugins

FROM ${ROUNDCUBE_IMAGE}
# The entrypoint copies /usr/src/roundcubemail into the web root at start.
COPY --from=plugins /plugins/ /usr/src/roundcubemail/plugins/
LABEL org.opencontainers.image.title="Roundcube" \
      org.opencontainers.image.description="Roundcube webmail with the address book of the workspace's contacts home" \
      org.opencontainers.image.source="https://github.com/gentian-org/gentian-apps" \
      org.opencontainers.image.licenses="GPL-3.0-or-later AND GPL-2.0-or-later"
