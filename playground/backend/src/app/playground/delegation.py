"""Acting for a user: how the playground gets the one token it sends to agentbox.

This module is the reference for "an agent built with the Claude Agent SDK uses agentbox
on behalf of a user". agentbox takes identity from a verified access token and from nothing
else, so an agent that works for a person needs a token that says both who the person is
(``sub``) and which agent is acting (``act``). The playground gets one in two steps:

    ensure_delegation   once per user: record that this user lets this agent call agentbox.
                        POST <delegation endpoint>, authenticated with the USER's own access
                        token (the one the sign-in session holds).

    exchange_token      before an agent run: trade the user's access token for a short-lived
                        token for agentbox (OAuth 2.0 Token Exchange, RFC 8693).
                        POST <token endpoint>, authenticated as the AGENT (HTTP Basic).

What goes where:

    the user's access token   to the authorization server only (both calls above)
    the agent secret          to the authorization server only (exchange_token)
    the delegated token       to agentbox only; it is useless anywhere else (its audience)

None of the three is ever logged, put into an error message, or shown to the model.

Adapting to another authorization server: only the two functions talk to it. The token
exchange is standard RFC 8693 and usually needs no change beyond the endpoint. The
delegation call is specific to servers that record a user's consent through an API; with a
server that has no such call (consent is given on a page, or granted by an administrator),
make ``ensure_delegation`` a no-op. ``DelegatedTokens`` (the per-user cache) stays as it is.
"""

from __future__ import annotations

import asyncio
import time
from dataclasses import dataclass, field
from typing import Any, Protocol

import httpx

TOKEN_EXCHANGE_GRANT = "urn:ietf:params:oauth:grant-type:token-exchange"
ACCESS_TOKEN_TYPE = "urn:ietf:params:oauth:token-type:access_token"


@dataclass(frozen=True, slots=True)
class DelegationSettings:
    """Where the authorization server is and who the playground is there."""

    delegation_endpoint: str
    token_endpoint: str
    agent_id: str
    agent_secret: str = field(repr=False)
    # agentbox's API identifier: the `resource` of both calls and the `aud` of the result.
    resource: str
    scopes: tuple[str, ...]
    # Lifetime of a delegated token, in seconds.
    ttl_seconds: int = 900


class DelegationError(Exception):
    """The playground could not get a token to act for the user.

    ``error`` is the OAuth error code of the authorization server (or a word of ours); the
    text never contains a token, a secret or the server's free-form answer.
    """

    def __init__(self, step: str, error: str, status: int = 0) -> None:
        super().__init__(f"{step}: {error}" + (f" (HTTP {status})" if status else ""))
        self.step = step
        self.error = error
        self.status = status


@dataclass(frozen=True, slots=True)
class DelegatedToken:
    """An access token for agentbox: ``sub`` is the user, ``act`` is the playground's agent."""

    value: str = field(repr=False)
    # time.monotonic() at which it expires.
    expires_at: float


async def ensure_delegation(http: httpx.AsyncClient, settings: DelegationSettings, user_token: str) -> None:
    """Record that the signed-in user lets the playground's agent call agentbox.

    Creating a delegation that already exists is not an error (it stays, or becomes active
    again), so this is safe to repeat. It needs a user token whose scope allows the call
    (the sign-in scope ``user``), which is why the playground's sign-in asks for it.
    """
    try:
        response = await http.post(
            settings.delegation_endpoint,
            headers={"Authorization": f"Bearer {user_token}"},
            json={
                "agent_id": settings.agent_id,
                "resource": settings.resource,
                "scopes": list(settings.scopes),
                "ttl_sec": settings.ttl_seconds,
            },
        )
    except httpx.HTTPError as exc:
        raise DelegationError("create delegation", type(exc).__name__) from None
    if response.status_code != 200:
        raise DelegationError("create delegation", _oauth_error(response), response.status_code)


async def exchange_token(http: httpx.AsyncClient, settings: DelegationSettings, user_token: str) -> DelegatedToken:
    """Trade the user's access token for a short-lived token for agentbox (RFC 8693).

    The agent authenticates with its own id and secret; the user's token is the subject.
    The answer has no refresh token: when it expires, exchange again.
    """
    started = time.monotonic()
    try:
        response = await http.post(
            settings.token_endpoint,
            auth=httpx.BasicAuth(settings.agent_id, settings.agent_secret),
            data={
                "grant_type": TOKEN_EXCHANGE_GRANT,
                "subject_token": user_token,
                "subject_token_type": ACCESS_TOKEN_TYPE,
                "resource": settings.resource,
                "scope": " ".join(settings.scopes),
            },
        )
    except httpx.HTTPError as exc:
        raise DelegationError("token exchange", type(exc).__name__) from None
    if response.status_code != 200:
        raise DelegationError("token exchange", _oauth_error(response), response.status_code)
    body = _json_object(response)
    token, expires_in = body.get("access_token"), body.get("expires_in")
    if not isinstance(token, str) or not token:
        raise DelegationError("token exchange", "no access_token in the answer")
    if isinstance(expires_in, bool) or not isinstance(expires_in, int) or expires_in <= 0:
        raise DelegationError("token exchange", "no expires_in in the answer")
    return DelegatedToken(token, started + expires_in)


class TokenSource(Protocol):
    """Gives the token an agent run sends to agentbox for one user."""

    async def token_for(self, subject: str, user_token: str | None) -> str: ...

    def cached(self, subject: str) -> str | None:
        """A token obtained earlier that is still valid, for cleaning up after a turn."""
        ...

    def forget(self, subject: str) -> None:
        """Drop the cached token, for example after agentbox refused it."""
        ...


class DelegatedTokens:
    """``ensure_delegation`` + ``exchange_token`` with a per-user cache.

    A cached token is reused while it is valid for at least ``min_remaining`` more seconds
    (the longest an agent run may take), so a run never starts with a token that expires
    under it. The cache is keyed by the subject of the verified session, never by anything
    a request says.
    """

    def __init__(self, http: httpx.AsyncClient, settings: DelegationSettings, *, min_remaining: float) -> None:
        self._http = http
        self._settings = settings
        self._min_remaining = min_remaining
        self._tokens: dict[str, DelegatedToken] = {}
        self._delegated: set[str] = set()
        self._locks: dict[str, asyncio.Lock] = {}

    async def token_for(self, subject: str, user_token: str | None) -> str:
        if not user_token:
            raise DelegationError("token exchange", "no user session")
        async with self._locks.setdefault(subject, asyncio.Lock()):
            cached = self._tokens.get(subject)
            if cached is not None and cached.expires_at - time.monotonic() >= self._min_remaining:
                return cached.value
            self._tokens.pop(subject, None)
            if subject not in self._delegated:
                await ensure_delegation(self._http, self._settings, user_token)
                self._delegated.add(subject)
            try:
                token = await exchange_token(self._http, self._settings, user_token)
            except DelegationError as exc:
                if exc.error == "invalid_grant":
                    # The delegation was revoked (or the user's token is no longer good).
                    # The next attempt creates it again.
                    self._delegated.discard(subject)
                raise
            self._tokens[subject] = token
            return token.value

    def cached(self, subject: str) -> str | None:
        token = self._tokens.get(subject)
        if token is None or token.expires_at - time.monotonic() < 15:
            return None
        return token.value

    def forget(self, subject: str) -> None:
        self._tokens.pop(subject, None)


class StaticToken:
    """A ready token for agentbox, for local work and the live smoke test only.

    Every caller acts as the one identity in that token, so it must never be configured in
    a deployment that more than one person can reach.
    """

    def __init__(self, token: str) -> None:
        self._token = token

    async def token_for(self, subject: str, user_token: str | None) -> str:
        return self._token

    def cached(self, subject: str) -> str | None:
        return self._token

    def forget(self, subject: str) -> None:
        return None


def _json_object(response: httpx.Response) -> dict[str, Any]:
    try:
        body: object = response.json()
    except ValueError:
        return {}
    return body if isinstance(body, dict) else {}


def _oauth_error(response: httpx.Response) -> str:
    """The server's error code, and only that: a description could echo what was sent."""
    code = _json_object(response).get("error")
    if isinstance(code, str) and code and len(code) <= 64 and code.replace("_", "").isalnum():
        return code
    return "request refused"
