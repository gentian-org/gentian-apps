"""A person's access token of the tenant's realm, on Paperless's API.

A program that acts for a person on the platform (an agent bridge) holds no
credential of Paperless's. It is handed that person's token, issued by the
tenant's realm for this Paperless and nothing else, and calls the API with it.
Paperless then decides what the call may see and change by that person's
rights, and its log names the person.

Good means: signed with a key the realm publishes, issued by the tenant's
realm, made out to this Paperless, an access token, not expired, and naming a
person who has an account here. Accounts are made at a person's first sign-in
(allauth, from the realm's claims) and found again by the token's subject,
which is what allauth keeps as the account's uid.

Configured by the environment the chart sets:

  GENTIAN_REALM_ISSUER    the realm's issuer, as tokens name it
  GENTIAN_TOKEN_AUDIENCE  the name the realm makes tokens for this Paperless
                          out to
  GENTIAN_REALM_PROVIDER  allauth's provider id for the realm

While the issuer or the audience is unset, no token is accepted.
"""

from __future__ import annotations

import os
import threading
import time

import httpx
import jwt
from allauth.socialaccount.models import SocialAccount
from rest_framework import authentication
from rest_framework import exceptions

# How long the realm's keys are kept, and how soon they may be asked for again:
# a token naming a key that is not known costs one fetch, so that a rotated key
# is not an outage, but a stream of such tokens is not a stream of fetches.
KEYS_TTL = 600
KEYS_MIN_INTERVAL = 10
FETCH_TIMEOUT = 5

_lock = threading.Lock()
_keys: dict[str, jwt.PyJWK] = {}
_fetched = 0.0
_source = ""


class Refused(Exception):
    """The token is not good here. The message names no part of the token."""


def issuer() -> str:
    return (os.environ.get("GENTIAN_REALM_ISSUER") or "").strip().rstrip("/")


def audience() -> str:
    return (os.environ.get("GENTIAN_TOKEN_AUDIENCE") or "").strip()


def provider() -> str:
    return (os.environ.get("GENTIAN_REALM_PROVIDER") or "gentian").strip()


def configured() -> bool:
    return bool(issuer() and audience())


def _fetch_keys(endpoint: str) -> dict[str, jwt.PyJWK]:
    response = httpx.get(endpoint, timeout=FETCH_TIMEOUT)
    response.raise_for_status()
    found = {}
    for data in response.json().get("keys", []):
        if (
            data.get("kty") != "RSA"
            or data.get("use", "sig") != "sig"
            or not data.get("kid")
        ):
            continue
        try:
            found[data["kid"]] = jwt.PyJWK(data, algorithm="RS256")
        except jwt.PyJWTError:
            continue
    return found


def _key(kid) -> jwt.PyJWK:
    global _keys, _fetched, _source
    endpoint = issuer() + "/protocol/openid-connect/certs"
    with _lock:
        now = time.monotonic()
        if _source != endpoint:
            _keys, _fetched, _source = {}, 0.0, endpoint
        stale = not _fetched or now - _fetched > KEYS_TTL
        unknown = kid not in _keys and now - _fetched > KEYS_MIN_INTERVAL
        if stale or unknown:
            try:
                _keys = _fetch_keys(endpoint)
            except (httpx.HTTPError, ValueError):
                raise Refused("the realm's keys could not be read") from None
            _fetched = time.monotonic()
        key = _keys.get(kid) if isinstance(kid, str) else None
    if key is None:
        raise Refused("the token is signed with an unknown key")
    return key


def verify(token: str) -> dict:
    """The claims of a token that is good here, or Refused."""
    if not configured():
        raise Refused("this Paperless accepts no token of the realm")
    try:
        header = jwt.get_unverified_header(token)
    except jwt.PyJWTError:
        raise Refused("the token is not readable") from None
    # One algorithm, named here and not taken from the token: the realm signs
    # access tokens with RS256.
    if header.get("alg") != "RS256":
        raise Refused("the token is signed in a way the realm does not sign")
    try:
        claims = jwt.decode(
            token,
            _key(header.get("kid")),
            algorithms=["RS256"],
            audience=audience(),
            issuer=issuer(),
            options={"require": ["exp", "iss", "aud", "sub"]},
        )
    except jwt.ExpiredSignatureError:
        raise Refused("the token has expired") from None
    except jwt.InvalidAudienceError:
        raise Refused("the token is not made out to this Paperless") from None
    except jwt.InvalidIssuerError:
        raise Refused("the token is of another realm") from None
    except jwt.InvalidSignatureError:
        raise Refused("the token's signature is not the realm's") from None
    except jwt.PyJWTError:
        raise Refused("the token is not good here") from None
    if claims.get("typ") != "Bearer":
        raise Refused("this is not an access token")
    if not isinstance(claims.get("sub"), str) or not claims["sub"]:
        raise Refused("the token names no person")
    return claims


class RealmTokenAuthentication(authentication.BaseAuthentication):
    """`Authorization: Bearer <token of the realm>` on the API."""

    keyword = "Bearer"

    def authenticate(self, request):
        parts = authentication.get_authorization_header(request).split()
        if not parts or parts[0].lower() != b"bearer":
            return None
        if len(parts) != 2:
            raise exceptions.AuthenticationFailed("The bearer token is malformed.")
        try:
            token = parts[1].decode("ascii")
        except UnicodeDecodeError:
            raise exceptions.AuthenticationFailed(
                "The bearer token is malformed."
            ) from None
        try:
            claims = verify(token)
        except Refused as refused:
            raise exceptions.AuthenticationFailed(
                f"The token is refused: {refused}."
            ) from None
        account = (
            SocialAccount.objects.select_related("user")
            .filter(provider=provider(), uid=claims["sub"])
            .first()
        )
        if account is None or not account.user.is_active:
            # An account is made at a person's first sign-in; the token is
            # good, the person has simply never been here.
            raise exceptions.AuthenticationFailed(
                "This person has no account in Paperless yet: they sign in to it once first.",
            )
        return (account.user, claims)

    def authenticate_header(self, request):
        return f'{self.keyword} realm="api"'


def reset_for_tests() -> None:
    global _keys, _fetched, _source
    with _lock:
        _keys, _fetched, _source = {}, 0.0, ""
