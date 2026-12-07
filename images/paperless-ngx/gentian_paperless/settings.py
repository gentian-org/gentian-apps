"""Paperless-ngx's settings with Gentian's sign-in rules.

Everything is upstream's (paperless.settings) except who may sign in and how:

- On the API, a person's access token of the tenant's realm, made out to this
  Paperless (gentian_paperless.auth.RealmTokenAuthentication). That is how an
  agent bridge calls Paperless for a person, and it holds no credential of
  Paperless's own to do it.
- A session, which only the realm's sign-in makes: no password of a person is
  taken anywhere, neither in a form, nor on the admin's page, nor as HTTP basic
  credentials (gentian_paperless.backends).
- HTTP basic credentials of the technical account the profile's Jobs use,
  PAPERLESS_ADMIN_USER, on the API and nowhere else.

What is dropped: Paperless's own API tokens (a person could make one in their
profile and it would bypass the realm), and the remote-user header and the
automatic sign-in, which the chart never switches on and which would trust
whoever can reach the pod.
"""

from paperless.settings import *  # noqa: F403
from paperless.settings import REST_FRAMEWORK

REST_FRAMEWORK["DEFAULT_AUTHENTICATION_CLASSES"] = [
    # First, so that its challenge is the one a refused request is answered
    # with: Bearer.
    "gentian_paperless.auth.RealmTokenAuthentication",
    # Upstream's, which refuses an account with a second factor; the backends
    # below are what limit it to the technical account.
    "paperless.auth.PaperlessBasicAuthentication",
    "rest_framework.authentication.SessionAuthentication",
]

AUTHENTICATION_BACKENDS = [
    # Object permissions only; it signs nobody in.
    "guardian.backends.ObjectPermissionBackend",
    "gentian_paperless.backends.TechnicalAccountBackend",
    "gentian_paperless.backends.RealmSessionBackend",
]

# Sessions are made by the realm's sign-in alone (above), so these stay off
# whatever the environment says.
AUTO_LOGIN_USERNAME = None
MIDDLEWARE = [  # noqa: F405
    m
    for m in MIDDLEWARE  # noqa: F405
    if m
    not in (
        "paperless.auth.HttpRemoteUserMiddleware",
        "paperless.auth.AutoLoginMiddleware",
    )
]
