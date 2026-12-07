"""The image's settings for its tests: the cache in memory, as the test stage
runs no Redis. Sign-in is exactly the image's (gentian_paperless.settings)."""

from gentian_paperless.settings import *  # noqa: F403

CACHES = {
    "default": {"BACKEND": "django.core.cache.backends.locmem.LocMemCache"},
    "read-cache": {"BACKEND": "django.core.cache.backends.locmem.LocMemCache"},
}
