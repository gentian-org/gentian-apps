# Gentian Nextcloud base image.
#
# ONE image, not a bundle chain. The previous build was four cumulative targets
# (base -> office -> officeplus -> suite), each baking more apps into
# /usr/src/nextcloud/apps/ and thereby *enabling* them. That allowed exactly four
# combinations, so a tenant wanting files + calendar but not office could not have it.
#
# Now every optional app is staged in /usr/src/gentian-addons/, OUTSIDE the tree the
# entrypoint syncs, and the activation hook copies the selected ones into
# /var/www/html/custom_apps/ before enabling them.
#
# Staging directly in /usr/src/nextcloud/custom_apps/ does not work, and the reason is
# easy to miss. The entrypoint syncs /usr/src/nextcloud/ over the volume but excludes
# /custom_apps/ (see /upgrade.exclude), then copies it only as a special case:
#
#     for dir in config data custom_apps themes; do
#         if [ ! -d "/var/www/html/$dir" ] || directory_empty "/var/www/html/$dir"; then
#
# So it lands once, on a volume where that directory is still empty, and never again.
# Any tenant installed before an addon was added to the image would never receive it,
# and the failure is silent: `occ app:enable` simply reports the app does not exist.
#
# Copying at activation time instead is idempotent and works on existing installs.
# Nextcloud does not run an app merely because it is present — it must be enabled — so
# the same image still serves any subset.
#
# user_oidc stays in apps/ and stays enabled: it is platform SSO, not optional.
#
# Every key of versions.env is passed as a build argument (CI's image action,
# or build.sh locally), and no ARG here has a default: a version is written
# in versions.env and nowhere else.
# See BUNDLE.md beside this file.

ARG NEXTCLOUD_VERSION
ARG NEXTCLOUD_DIGEST

FROM docker.io/library/nextcloud:${NEXTCLOUD_VERSION}@${NEXTCLOUD_DIGEST} AS base

USER root

COPY patches /tmp/patches

# Platform SSO — always present, always enabled.
ARG USER_OIDC_VERSION
ARG USER_OIDC_SHA256

# Optional apps, staged disabled. Selected per tenant via spec.apps[].addons.
ARG RICHDOCUMENTS_VERSION
ARG RICHDOCUMENTS_SHA256
ARG FORMS_VERSION
ARG FORMS_SHA256
ARG MAIL_VERSION
ARG MAIL_SHA256
ARG CALENDAR_VERSION
ARG CALENDAR_SHA256
ARG CONTACTS_VERSION
ARG CONTACTS_SHA256
ARG TASKS_VERSION
ARG TASKS_SHA256
ARG DECK_VERSION
ARG DECK_SHA256
ARG COLLECTIVES_VERSION
ARG COLLECTIVES_SHA256
ARG SPREED_VERSION
ARG SPREED_SHA256

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl patch; \
    rm -rf /var/lib/apt/lists/*; \
    \
    # --- platform SSO: enabled, so it belongs in apps/ ---------------------- \
    curl -fsSL -o /tmp/user_oidc.tar.gz \
      "https://github.com/nextcloud-releases/user_oidc/releases/download/v${USER_OIDC_VERSION}/user_oidc-v${USER_OIDC_VERSION}.tar.gz"; \
    echo "${USER_OIDC_SHA256}  /tmp/user_oidc.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/user_oidc.tar.gz -C /usr/src/nextcloud/apps/; \
    chown -R www-data:www-data /usr/src/nextcloud/apps/user_oidc; \
    \
    # --- optional apps: staged outside the synced tree, left disabled ------- \
    # Each tarball must be the one whose SHA-256 versions.env pins beside its \
    # version: a release replaced upstream fails the build. \
    mkdir -p /usr/src/gentian-addons; \
    fetch_addon() { \
      url="$1"; sha256="$2"; \
      curl -fsSL -o /tmp/addon.tar.gz "$url"; \
      echo "${sha256}  /tmp/addon.tar.gz" | sha256sum -c -; \
      tar -xzf /tmp/addon.tar.gz -C /usr/src/gentian-addons/; \
      rm -f /tmp/addon.tar.gz; \
    }; \
    fetch_addon "https://github.com/nextcloud-releases/richdocuments/releases/download/v${RICHDOCUMENTS_VERSION}/richdocuments-v${RICHDOCUMENTS_VERSION}.tar.gz" "${RICHDOCUMENTS_SHA256}"; \
    fetch_addon "https://github.com/nextcloud-releases/forms/releases/download/v${FORMS_VERSION}/forms-v${FORMS_VERSION}.tar.gz" "${FORMS_SHA256}"; \
    fetch_addon "https://github.com/nextcloud-releases/mail/releases/download/v${MAIL_VERSION}/mail-v${MAIL_VERSION}.tar.gz" "${MAIL_SHA256}"; \
    fetch_addon "https://github.com/nextcloud-releases/calendar/releases/download/v${CALENDAR_VERSION}/calendar-v${CALENDAR_VERSION}.tar.gz" "${CALENDAR_SHA256}"; \
    fetch_addon "https://github.com/nextcloud-releases/contacts/releases/download/v${CONTACTS_VERSION}/contacts-v${CONTACTS_VERSION}.tar.gz" "${CONTACTS_SHA256}"; \
    fetch_addon "https://github.com/nextcloud/tasks/releases/download/v${TASKS_VERSION}/tasks.tar.gz" "${TASKS_SHA256}"; \
    fetch_addon "https://github.com/nextcloud-releases/deck/releases/download/v${DECK_VERSION}/deck-v${DECK_VERSION}.tar.gz" "${DECK_SHA256}"; \
    fetch_addon "https://github.com/nextcloud/collectives/releases/download/v${COLLECTIVES_VERSION}/collectives-${COLLECTIVES_VERSION}.tar.gz" "${COLLECTIVES_SHA256}"; \
    fetch_addon "https://github.com/nextcloud-releases/spreed/releases/download/v${SPREED_VERSION}/spreed-v${SPREED_VERSION}.tar.gz" "${SPREED_SHA256}"; \
    rm -f /tmp/*.tar.gz; \
    \
    # --- our patches on staged apps, patches/<app>/*.patch ------------------ \
    # A patch that no longer applies fails the build, so a version bump in \
    # versions.env cannot drop one silently. .gentian-patches records what was \
    # applied, so the profile's start hook re-copies an app whose patches \
    # changed although its version did not. \
    for app_dir in /tmp/patches/*/; do \
      app="$(basename "$app_dir")"; \
      for p in "$app_dir"*.patch; do \
        patch -p1 --forward --no-backup-if-mismatch -d "/usr/src/gentian-addons/$app" < "$p"; \
      done; \
      (cd "$app_dir" && sha256sum *.patch) > "/usr/src/gentian-addons/$app/.gentian-patches"; \
    done; \
    rm -rf /tmp/patches; \
    chown -R www-data:www-data /usr/src/gentian-addons; \
    \
    # --- Gentian runtime adjustments --------------------------------------- \
    printf '%s\n' 'redis.session.locking_enabled = 0' > /usr/local/etc/php/conf.d/zz-gentian-redis-session.ini; \
    sed -i 's/Listen 80/Listen 8080/' /etc/apache2/ports.conf; \
    sed -i 's/<VirtualHost \*:80>/<VirtualHost \*:8080>/' /etc/apache2/sites-available/000-default.conf; \
    chown -R www-data:www-data /usr/local/etc/php/conf.d; \
    chown -R www-data:www-data /var/run/apache2 /var/log/apache2 /var/lock/apache2 /var/lib/apache2 /etc/apache2

# Where the platform's Office tiles land (apps/gentian_launch, this repository).
# Enabled like user_oidc: the profile's hooks copy it from apps/ into
# custom_apps/ on every start, so an existing install receives it too.
COPY --chown=www-data:www-data apps/gentian_launch /usr/src/nextcloud/apps/gentian_launch

USER www-data

LABEL org.opencontainers.image.title="Gentian Nextcloud" \
      org.opencontainers.image.description="Nextcloud with user_oidc enabled and the Gentian addon set staged (disabled) in /usr/src/gentian-addons" \
      org.gentian.nextcloud.base="${NEXTCLOUD_VERSION}" \
      org.gentian.apps.user_oidc="${USER_OIDC_VERSION}" \
      org.gentian.addons.richdocuments="${RICHDOCUMENTS_VERSION}" \
      org.gentian.addons.forms="${FORMS_VERSION}" \
      org.gentian.addons.mail="${MAIL_VERSION}" \
      org.gentian.addons.calendar="${CALENDAR_VERSION}" \
      org.gentian.addons.contacts="${CONTACTS_VERSION}" \
      org.gentian.addons.tasks="${TASKS_VERSION}" \
      org.gentian.addons.deck="${DECK_VERSION}" \
      org.gentian.addons.collectives="${COLLECTIVES_VERSION}" \
      org.gentian.addons.spreed="${SPREED_VERSION}"
