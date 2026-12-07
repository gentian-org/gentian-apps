"""Who may sign in with a password: the technical account, on the API only.

Django asks every backend in AUTHENTICATION_BACKENDS for a username and a
password: the admin's sign-in page, allauth's forms and DRF's basic
authentication all do. Upstream lists Django's ModelBackend and allauth's
backend, and either accepts any account with a usable password. A person's
account made by the realm's sign-in has none, but Paperless lets a person set
one in their profile, and from then on it would be a way in that goes around
the realm.
"""

import os

from allauth.account.auth_backends import AuthenticationBackend
from django.contrib.auth.backends import ModelBackend


def technical_account() -> str:
    return (os.environ.get("PAPERLESS_ADMIN_USER") or "").strip()


class TechnicalAccountBackend(ModelBackend):
    """The account the profile's Jobs call the API as, with HTTP basic
    credentials, and no other account and no other path.

    Not on the admin's sign-in page either: the account is the Jobs', and
    nobody signs in as it in a browser.
    """

    def authenticate(self, request, username=None, password=None, **kwargs):
        name = technical_account()
        if not name or username != name:
            return None
        if request is None or not request.path_info.startswith("/api/"):
            return None
        return super().authenticate(
            request, username=username, password=password, **kwargs
        )


class RealmSessionBackend(AuthenticationBackend):
    """allauth's backend, for the sessions the realm's sign-in makes, taking
    no password.

    allauth signs a person in with the first backend that is its own
    (isinstance), and a session names that backend: so it stays, as a
    subclass, and keeps finding the person a session is for. What it no
    longer does is check a username and a password.
    """

    def authenticate(self, request, **credentials):
        return None
