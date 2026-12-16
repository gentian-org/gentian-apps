# Gentian Paperless-ngx image: upstream's image with one Django package added,
# gentian_paperless, which is also the settings module the image starts with.
# Paperless's own code is not changed: the package imports upstream's settings
# and replaces only who may sign in, and how (gentian_paperless/settings.py).
#
# - A person's token of the tenant's realm, made out to this Paperless, is
#   taken on the API: what an agent bridge calls Paperless with for a person.
# - Otherwise people come in only through the realm's sign-in. No password of
#   theirs, no API token of Paperless's and no other header is accepted.
# - The technical account the profile's Jobs use answers on the API alone, with
#   HTTP basic credentials.
#
# Every key of versions.env is passed as a build argument (CI's image action,
# or build.sh locally), and no ARG here has a default: a version is written
# in versions.env and nowhere else.

ARG PAPERLESS_VERSION
ARG PAPERLESS_DIGEST

FROM ghcr.io/paperless-ngx/paperless-ngx:${PAPERLESS_VERSION}@${PAPERLESS_DIGEST} AS app

COPY gentian_paperless /usr/src/paperless/src/gentian_paperless

# Every entry point (manage.py, the ASGI server, Celery) only defaults the
# settings module, so this one is what they all load.
ENV DJANGO_SETTINGS_MODULE=gentian_paperless.settings

# The package's tests, against this image's Django, allauth and Paperless:
# `docker buildx build --target test images/paperless-ngx` fails when one does.
# Not part of the image that is published.
FROM app AS test
WORKDIR /usr/src/paperless/src
RUN mkdir -p /tmp/test-data /tmp/test-media && \
    PAPERLESS_DATA_DIR=/tmp/test-data PAPERLESS_MEDIA_ROOT=/tmp/test-media \
    PAPERLESS_SECRET_KEY=test GENTIAN_TOKEN_AUDIENCE=paperless-ngx-ce \
    GENTIAN_REALM_ISSUER=https://id.example/auth/realms/acme \
    GENTIAN_REALM_PROVIDER=gentian PAPERLESS_ADMIN_USER=gentian-bootstrap-admin \
    DJANGO_SETTINGS_MODULE=gentian_paperless.tests.settings \
    python3 manage.py test gentian_paperless --noinput -v 2

FROM app
