"""Who may call Paperless, and how, with gentian_paperless's settings.

Run in the image's test stage (Dockerfile), against the image's own Django,
allauth, DRF and Paperless. The realm is a key made here: its key set is
what _fetch_keys answers.
"""

import time
from unittest import mock

import jwt
from allauth.socialaccount.models import SocialAccount
from cryptography.hazmat.primitives.asymmetric import rsa
from django.contrib.auth import authenticate
from django.contrib.auth.models import User
from django.test import RequestFactory
from django.test import TestCase
from rest_framework.authtoken.models import Token
from rest_framework.test import APIClient

from gentian_paperless import auth

ISSUER = "https://id.example/auth/realms/acme"
AUDIENCE = "paperless-ngx-ce"
TECHNICAL = "gentian-bootstrap-admin"
PROFILE = "/api/profile/"


def _key():
    return rsa.generate_private_key(public_exponent=65537, key_size=2048)


REALM_KEY = _key()
OTHER_KEY = _key()


def _keys():
    data = jwt.algorithms.RSAAlgorithm.to_jwk(REALM_KEY.public_key(), as_dict=True)
    data.update({"kid": "realm-1", "use": "sig", "alg": "RS256"})
    return {"realm-1": jwt.PyJWK(data, algorithm="RS256")}


def token(key=REALM_KEY, kid="realm-1", algorithm="RS256", **claims):
    body = {
        "iss": ISSUER,
        "aud": [AUDIENCE, "account"],
        "sub": "person-1",
        "typ": "Bearer",
        "exp": int(time.time()) + 300,
        "iat": int(time.time()),
    }
    body.update(claims)
    return jwt.encode(
        {k: v for k, v in body.items() if v is not None},
        key,
        algorithm=algorithm,
        headers={"kid": kid},
    )


class SignInTest(TestCase):
    def setUp(self):
        auth.reset_for_tests()
        patcher = mock.patch.object(
            auth, "_fetch_keys", side_effect=lambda endpoint: _keys()
        )
        self.fetches = patcher.start()
        self.addCleanup(patcher.stop)

        self.person = User.objects.create_user("ana", email="ana@example.com")
        self.person.set_unusable_password()
        self.person.save()
        SocialAccount.objects.create(
            user=self.person, provider="gentian", uid="person-1"
        )

        self.technical = User.objects.create_superuser(
            TECHNICAL, password="technical-secret"
        )
        self.client = APIClient()

    def call(self, header=None, path=PROFILE):
        if header is not None:
            self.client.credentials(HTTP_AUTHORIZATION=header)
        return self.client.get(path)

    def refused(self, response, words):
        self.assertEqual(response.status_code, 401, response.content)
        self.assertIn(words, response.json()["detail"])

    # --- the realm's token -------------------------------------------------

    def test_a_good_token_is_the_person_it_names(self):
        response = self.call("Bearer " + token())
        self.assertEqual(response.status_code, 200, response.content)
        self.assertEqual(response.json()["email"], "ana@example.com")
        self.assertEqual(
            self.fetches.call_args.args[0], ISSUER + "/protocol/openid-connect/certs"
        )

    def test_without_credentials_the_challenge_is_bearer(self):
        response = self.call()
        self.assertEqual(response.status_code, 401)
        self.assertTrue(response["WWW-Authenticate"].startswith("Bearer"))

    def test_a_token_for_another_app_is_refused(self):
        self.refused(
            self.call("Bearer " + token(aud="odoo-base-ce")),
            "not made out to this Paperless",
        )

    def test_a_token_of_another_realm_is_refused(self):
        self.refused(
            self.call("Bearer " + token(iss="https://id.example/auth/realms/other")),
            "another realm",
        )

    def test_an_expired_token_is_refused(self):
        self.refused(self.call("Bearer " + token(exp=int(time.time()) - 5)), "expired")

    def test_a_token_signed_with_another_key_is_refused(self):
        self.refused(self.call("Bearer " + token(key=OTHER_KEY)), "signature")

    def test_a_token_naming_an_unknown_key_is_refused_and_asks_the_realm_once(self):
        self.refused(self.call("Bearer " + token(kid="realm-9")), "unknown key")
        self.refused(self.call("Bearer " + token(kid="realm-9")), "unknown key")
        self.assertEqual(self.fetches.call_count, 1)

    def test_a_token_signed_another_way_is_refused(self):
        self.refused(
            self.call("Bearer " + token(key="shared", algorithm="HS256")),
            "does not sign",
        )

    def test_an_id_token_is_refused(self):
        self.refused(self.call("Bearer " + token(typ="ID")), "not an access token")

    def test_a_person_without_an_account_here_is_refused(self):
        self.refused(
            self.call("Bearer " + token(sub="person-2")), "no account in Paperless yet"
        )

    def test_a_disabled_account_is_refused(self):
        self.person.is_active = False
        self.person.save()
        self.refused(self.call("Bearer " + token()), "no account in Paperless yet")

    def test_without_an_audience_configured_no_token_is_taken(self):
        with mock.patch.dict("os.environ", {"GENTIAN_TOKEN_AUDIENCE": ""}):
            self.refused(self.call("Bearer " + token()), "accepts no token")

    def test_garbage_is_refused(self):
        self.refused(self.call("Bearer not-a-token"), "not readable")

    # --- no other way in for a person --------------------------------------

    def test_a_persons_password_is_taken_nowhere(self):
        self.person.set_password("person-secret")
        self.person.save()
        for path in ("/admin/login/", "/accounts/login/", "/api/token/"):
            request = RequestFactory().post(path)
            self.assertIsNone(
                authenticate(request, username="ana", password="person-secret"), path
            )
        response = self.client.get(
            PROFILE, HTTP_AUTHORIZATION=_basic("ana", "person-secret")
        )
        self.assertEqual(response.status_code, 401)

    def test_paperless_api_tokens_are_not_taken(self):
        key = Token.objects.create(user=self.person).key
        self.assertEqual(self.call("Token " + key).status_code, 401)

    def test_the_remote_user_header_is_not_taken(self):
        response = self.client.get(PROFILE, HTTP_REMOTE_USER="ana")
        self.assertEqual(response.status_code, 401)

    # --- the technical account ---------------------------------------------

    def test_the_technical_account_calls_the_api_with_basic_credentials(self):
        response = self.client.get(
            PROFILE, HTTP_AUTHORIZATION=_basic(TECHNICAL, "technical-secret")
        )
        self.assertEqual(response.status_code, 200, response.content)

    def test_the_technical_account_does_not_sign_in_in_a_browser(self):
        request = RequestFactory().post("/admin/login/")
        self.assertIsNone(
            authenticate(request, username=TECHNICAL, password="technical-secret")
        )
        request = RequestFactory().post("/accounts/login/")
        self.assertIsNone(
            authenticate(request, username=TECHNICAL, password="technical-secret")
        )


def _basic(user, password):
    import base64

    return "Basic " + base64.b64encode(f"{user}:{password}".encode()).decode()
