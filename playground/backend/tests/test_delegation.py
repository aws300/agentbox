"""The reference flow: the two requests at the authorization server, exactly as specified."""

from __future__ import annotations

import asyncio
import base64
import logging
from urllib.parse import parse_qs

import httpx
import pytest
import structlog

from app.playground.delegation import (
    DelegatedTokens,
    DelegationError,
    DelegationSettings,
    ensure_delegation,
    exchange_token,
)

USER_TOKEN = "user-access-token-SECRET"
AGENT_SECRET = "agent-secret-SECRET"
DELEGATED = "delegated-token-SECRET"
SETTINGS = DelegationSettings(
    delegation_endpoint="https://issuer.example.com/auth/v1/user/delegations",
    token_endpoint="https://issuer.example.com/auth/v1/token",
    agent_id="agent-1",
    agent_secret=AGENT_SECRET,
    resource="https://agentbox.example.com",
    scopes=("box:use", "search:use"),
    ttl_seconds=900,
)


class AuthorizationServer:
    """A stand-in that records what it was sent."""

    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []
        self.exchange_status = 200
        self.exchange_body: dict[str, object] = {
            "access_token": DELEGATED,
            "token_type": "Bearer",
            "expires_in": 900,
            "scope": "box:use search:use",
        }
        self.delegation_status = 200

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if request.url.path == "/auth/v1/user/delegations":
            return httpx.Response(self.delegation_status, json={"id": "d1", "status": "active", "ttl_sec": 900})
        if request.url.path == "/auth/v1/token":
            return httpx.Response(self.exchange_status, json=self.exchange_body)
        return httpx.Response(404)

    def client(self) -> httpx.AsyncClient:
        return httpx.AsyncClient(transport=httpx.MockTransport(self))

    def paths(self) -> list[str]:
        return [request.url.path for request in self.requests]


def test_ensure_delegation_sends_the_users_own_token_and_the_grant() -> None:
    server = AuthorizationServer()

    async def run() -> None:
        async with server.client() as http:
            await ensure_delegation(http, SETTINGS, USER_TOKEN)

    asyncio.run(run())
    (request,) = server.requests
    assert request.method == "POST"
    assert str(request.url) == "https://issuer.example.com/auth/v1/user/delegations"
    assert request.headers["authorization"] == f"Bearer {USER_TOKEN}"
    assert request.headers["content-type"] == "application/json"
    assert httpx.Response(200, content=request.content).json() == {
        "agent_id": "agent-1",
        "resource": "https://agentbox.example.com",
        "scopes": ["box:use", "search:use"],
        "ttl_sec": 900,
    }
    # The agent's secret has no business in this call.
    assert AGENT_SECRET.encode() not in request.content


def test_exchange_token_is_rfc_8693_with_the_agent_as_the_client() -> None:
    server = AuthorizationServer()

    async def run() -> str:
        async with server.client() as http:
            return (await exchange_token(http, SETTINGS, USER_TOKEN)).value

    assert asyncio.run(run()) == DELEGATED
    (request,) = server.requests
    assert request.method == "POST"
    assert str(request.url) == "https://issuer.example.com/auth/v1/token"
    basic = base64.b64encode(f"agent-1:{AGENT_SECRET}".encode()).decode()
    assert request.headers["authorization"] == f"Basic {basic}"
    assert request.headers["content-type"] == "application/x-www-form-urlencoded"
    assert parse_qs(request.content.decode()) == {
        "grant_type": ["urn:ietf:params:oauth:grant-type:token-exchange"],
        "subject_token": [USER_TOKEN],
        "subject_token_type": ["urn:ietf:params:oauth:token-type:access_token"],
        "resource": ["https://agentbox.example.com"],
        "scope": ["box:use search:use"],
    }


def test_first_use_creates_the_delegation_then_the_token_is_cached_per_user() -> None:
    server = AuthorizationServer()

    async def run() -> None:
        async with server.client() as http:
            tokens = DelegatedTokens(http, SETTINGS, min_remaining=600)
            assert await tokens.token_for("alice", USER_TOKEN) == DELEGATED
            assert await tokens.token_for("alice", USER_TOKEN) == DELEGATED
            assert server.paths() == ["/auth/v1/user/delegations", "/auth/v1/token"]
            # Another user has a delegation and a token of their own.
            await tokens.token_for("bob", "bob-token")
            assert server.paths()[2:] == ["/auth/v1/user/delegations", "/auth/v1/token"]
            assert server.requests[2].headers["authorization"] == "Bearer bob-token"
            assert tokens.cached("alice") == DELEGATED and tokens.cached("carol") is None

    asyncio.run(run())


def test_a_token_that_would_expire_during_a_turn_is_exchanged_again() -> None:
    server = AuthorizationServer()
    server.exchange_body["expires_in"] = 300

    async def run() -> None:
        async with server.client() as http:
            tokens = DelegatedTokens(http, SETTINGS, min_remaining=600)
            await tokens.token_for("alice", USER_TOKEN)
            await tokens.token_for("alice", USER_TOKEN)

    asyncio.run(run())
    # One delegation, two exchanges: 300 s of life is less than a turn may take.
    assert server.paths() == ["/auth/v1/user/delegations", "/auth/v1/token", "/auth/v1/token"]


def test_a_revoked_delegation_fails_once_and_is_created_again_on_the_next_attempt() -> None:
    server = AuthorizationServer()

    async def run() -> None:
        async with server.client() as http:
            tokens = DelegatedTokens(http, SETTINGS, min_remaining=600)
            server.exchange_status, server.exchange_body = 400, {"error": "invalid_grant", "error_description": "x"}
            with pytest.raises(DelegationError) as refused:
                await tokens.token_for("alice", USER_TOKEN)
            assert refused.value.error == "invalid_grant" and refused.value.status == 400
            server.exchange_status = 200
            server.exchange_body = {"access_token": DELEGATED, "expires_in": 900}
            assert await tokens.token_for("alice", USER_TOKEN) == DELEGATED

    asyncio.run(run())
    assert server.paths() == [
        "/auth/v1/user/delegations",
        "/auth/v1/token",
        "/auth/v1/user/delegations",
        "/auth/v1/token",
    ]


def test_without_a_session_token_nothing_is_sent() -> None:
    server = AuthorizationServer()

    async def run() -> None:
        async with server.client() as http:
            with pytest.raises(DelegationError):
                await DelegatedTokens(http, SETTINGS, min_remaining=600).token_for("guest", None)

    asyncio.run(run())
    assert server.requests == []


@pytest.mark.parametrize("failing", ["delegation", "exchange", "network"])
def test_no_token_or_secret_in_errors_logs_or_reprs(failing: str, caplog: pytest.LogCaptureFixture) -> None:
    server = AuthorizationServer()
    echo = {"error": "invalid_request", "error_description": f"bad token {USER_TOKEN} for {AGENT_SECRET}"}
    if failing == "delegation":
        server.delegation_status = 403
    elif failing == "exchange":
        server.exchange_status, server.exchange_body = 400, dict(echo)

    def handler(request: httpx.Request) -> httpx.Response:
        if failing == "network":
            raise httpx.ConnectError(f"cannot connect with {USER_TOKEN}", request=request)
        return server(request)

    async def run() -> str:
        async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
            tokens = DelegatedTokens(http, SETTINGS, min_remaining=600)
            with pytest.raises(DelegationError) as raised:
                await tokens.token_for("alice", USER_TOKEN)
            return f"{raised.value} {raised.value!r} {raised.value.__cause__!r} {tokens.__dict__!r}"

    caplog.set_level(logging.DEBUG)
    with structlog.testing.capture_logs() as logs:
        text = asyncio.run(run())
    everything = text + repr(SETTINGS) + repr(logs) + caplog.text
    for secret in (USER_TOKEN, AGENT_SECRET, DELEGATED):
        assert secret not in everything


def test_a_successful_run_logs_no_token(caplog: pytest.LogCaptureFixture) -> None:
    server = AuthorizationServer()

    async def run() -> str:
        async with server.client() as http:
            tokens = DelegatedTokens(http, SETTINGS, min_remaining=600)
            await tokens.token_for("alice", USER_TOKEN)
            return repr(tokens.__dict__)

    caplog.set_level(logging.DEBUG)
    with structlog.testing.capture_logs() as logs:
        state = asyncio.run(run())
    for secret in (USER_TOKEN, AGENT_SECRET, DELEGATED):
        assert secret not in state + repr(logs) + caplog.text
