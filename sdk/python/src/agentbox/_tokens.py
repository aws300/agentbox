"""Token providers. The SDK never obtains tokens itself; see the README for how to get one."""

from __future__ import annotations

import asyncio
import threading
import time
from collections.abc import Awaitable, Callable
from datetime import datetime

__all__ = ["AsyncCachedToken", "AsyncTokenProvider", "CachedToken", "StaticToken", "TokenProvider"]

TokenProvider = Callable[[], str]
"""Returns the access token for the next request. Called for every request."""

AsyncTokenProvider = Callable[[], str | Awaitable[str]]
"""Like TokenProvider, for AsyncClient; may be a coroutine function."""

DEFAULT_LEEWAY = 60.0


def _expiry_seconds(expiry: datetime | float | None) -> float:
    if expiry is None:
        return 0.0
    return expiry.timestamp() if isinstance(expiry, datetime) else float(expiry)


class StaticToken:
    """Always returns the same token. For tests and short demos: access tokens are short-lived."""

    def __init__(self, token: str) -> None:
        self._token = token

    def __call__(self) -> str:
        return self._token

    def __repr__(self) -> str:
        return "StaticToken([redacted])"


class CachedToken:
    """Keeps the token returned by ``fetch`` in memory until ``leeway`` seconds before it expires.

    ``fetch`` returns ``(token, expiry)``, where expiry is an aware datetime or a Unix time; a
    ``None`` expiry is not cached. Thread-safe; nothing is written to disk.
    """

    def __init__(
        self, fetch: Callable[[], tuple[str, datetime | float | None]], leeway: float = DEFAULT_LEEWAY
    ) -> None:
        self._fetch = fetch
        self._leeway = leeway
        self._lock = threading.Lock()
        self._token = ""
        self._expiry = 0.0

    def __call__(self) -> str:
        with self._lock:
            if self._token and self._expiry - time.time() > self._leeway:
                return self._token
            token, expiry = self._fetch()
            self._token, self._expiry = token, _expiry_seconds(expiry)
            return token

    def __repr__(self) -> str:
        return "CachedToken([redacted])"


class AsyncCachedToken:
    """CachedToken for AsyncClient: ``fetch`` is a coroutine function."""

    def __init__(
        self, fetch: Callable[[], Awaitable[tuple[str, datetime | float | None]]], leeway: float = DEFAULT_LEEWAY
    ) -> None:
        self._fetch = fetch
        self._leeway = leeway
        self._lock: asyncio.Lock | None = None
        self._token = ""
        self._expiry = 0.0

    async def __call__(self) -> str:
        if self._lock is None:
            self._lock = asyncio.Lock()
        async with self._lock:
            if self._token and self._expiry - time.time() > self._leeway:
                return self._token
            token, expiry = await self._fetch()
            self._token, self._expiry = token, _expiry_seconds(expiry)
            return token

    def __repr__(self) -> str:
        return "AsyncCachedToken([redacted])"
