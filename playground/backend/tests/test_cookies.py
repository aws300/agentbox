from __future__ import annotations

import asyncio
import base64
import json
from collections.abc import Awaitable, Callable
from pathlib import Path
from typing import Any, cast

import httpx

from app.server.auth_interceptors import AuthInterceptor
from app.server.connect_app import build_connect_app
from app.server.cookies import (
    COOKIE_REFRESH_NAME,
    COOKIE_TOKEN_NAME,
    CookieAuthMiddleware,
    CookieManager,
)
from app.server.rpc import Rpc, Service, resolve
from app.services.auth_service import AuthService
from auth.v1 import auth_pb2
from infra.oidc import Claims, Discovery, OIDCProvider

_CONTRACT_PATH = Path(__file__).parents[2] / "contracts" / "cookie-session-cases.json"
_JWT = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLTEifQ.signature"

type Send = Callable[[dict[str, Any]], Awaitable[None]]


def _rpcs(auth_service: AuthService, provider: OIDCProvider) -> list[Rpc]:
    return resolve(
        [
            Service(auth_pb2.DESCRIPTOR.services_by_name["AuthService"], auth_service),
        ]
    )


def _fixture() -> dict[str, Any]:
    return cast(dict[str, Any], json.loads(_CONTRACT_PATH.read_text()))


def _key(value: str) -> bytes:
    return base64.urlsafe_b64decode(value + "=" * (-len(value) % 4))


def _scope(*headers: tuple[bytes, bytes]) -> dict[str, Any]:
    return {
        "type": "http",
        "method": "POST",
        "path": "/auth.v1.AuthService/GetUserInfo",
        "scheme": "https",
        "server": ("api.example.com", 443),
        "headers": [(b"host", b"api.example.com"), *headers],
    }


async def _receive() -> dict[str, Any]:
    return {"type": "http.request", "body": b"", "more_body": False}


def _capture_messages(messages: list[dict[str, Any]]) -> Send:
    async def send(message: dict[str, Any]) -> None:
        messages.append(message)

    return send


async def _invoke(middleware: CookieAuthMiddleware, scope: dict[str, Any]) -> tuple[str, list[str]]:
    observed_authorization = ""
    sent: list[dict[str, Any]] = []

    async def app(inner_scope: dict[str, Any], receive: Any, send: Send) -> None:
        nonlocal observed_authorization
        headers = {key.decode().lower(): value.decode() for key, value in inner_scope["headers"]}
        observed_authorization = headers.get("authorization", "")
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b""})

    middleware._app = app

    async def send(message: dict[str, Any]) -> None:
        sent.append(message)

    await middleware(scope, _receive, send)
    set_cookies = [
        value.decode()
        for message in sent
        if message["type"] == "http.response.start"
        for key, value in message.get("headers", [])
        if key.lower() == b"set-cookie"
    ]
    return observed_authorization, set_cookies


def test_cookie_manager_shared_rotation_and_attributes() -> None:
    fixture = _fixture()
    manager = CookieManager(
        "*",
        _key(fixture["primary_key"]),
        _key(fixture["previous_key"]),
    )
    assert manager.decrypt(fixture["previous_ciphertext"]) == fixture["plaintext"]

    domain_cookie = manager.build_refresh_cookie(
        fixture["plaintext"],
        fixture["host"],
        fixture["expires_in"],
        secure=True,
    )
    assert f"Domain={fixture['domain']}" in domain_cookie
    assert f"Max-Age={fixture['max_age']}" in domain_cookie
    assert "HttpOnly" in domain_cookie
    assert "Secure" in domain_cookie
    assert "SameSite=Lax" in domain_cookie

    host_only = CookieManager("true", _key(fixture["primary_key"]))
    host_cookie = host_only.build_refresh_cookie(
        fixture["plaintext"],
        fixture["host"],
        fixture["expires_in"],
        secure=False,
    )
    assert "Domain=" not in host_cookie
    assert "Secure" not in host_cookie
    clear = manager.clear_cookies(fixture["host"], secure=True)
    assert len(clear) == 2
    assert all("Max-Age=0" in value for value in clear)


def test_token_cookie_injection_and_explicit_authorization_precedence() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://unused.example.com/token")
        middleware = CookieAuthMiddleware(_unreachable_app, manager, provider)
        try:
            encrypted = manager.encrypt(_JWT)
            authorization, _ = await _invoke(
                middleware,
                _scope((b"cookie", f"{COOKIE_TOKEN_NAME}={encrypted}".encode())),
            )
            assert authorization == f"Bearer {_JWT}"

            authorization, set_cookies = await _invoke(
                middleware,
                _scope(
                    (b"authorization", b"Bearer explicit-token"),
                    (b"cookie", f"{COOKIE_TOKEN_NAME}={encrypted}".encode()),
                ),
            )
            assert authorization == "Bearer explicit-token"
            assert set_cookies == []
        finally:
            await middleware.close()
            await provider.close()

    asyncio.run(run())


def test_refresh_failure_clears_both_cookies() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://issuer.example.com/token")
        middleware = CookieAuthMiddleware(_unreachable_app, manager, provider)
        await middleware._http.aclose()
        middleware._http = httpx.AsyncClient(
            transport=httpx.MockTransport(lambda request: httpx.Response(401, json={"error": "invalid_grant"})),
        )
        try:
            encrypted = manager.encrypt("refresh-token")
            authorization, set_cookies = await _invoke(
                middleware,
                _scope((b"cookie", f"{COOKIE_REFRESH_NAME}={encrypted}".encode())),
            )
            assert authorization == ""
            assert len(set_cookies) == 2
            assert any(value.startswith(f"{COOKIE_REFRESH_NAME}=") for value in set_cookies)
            assert any(value.startswith(f"{COOKIE_TOKEN_NAME}=") for value in set_cookies)
            assert all("Max-Age=0" in value for value in set_cookies)
        finally:
            await middleware.close()
            await provider.close()

    asyncio.run(run())


def test_refresh_is_deduplicated_rotated_and_injected() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://issuer.example.com/token")
        observed_authorizations: list[str] = []

        async def app(inner_scope: dict[str, Any], receive: Any, send: Send) -> None:
            headers = {key.decode().lower(): value.decode() for key, value in inner_scope["headers"]}
            observed_authorizations.append(headers.get("authorization", ""))
            await send({"type": "http.response.start", "status": 200, "headers": []})
            await send({"type": "http.response.body", "body": b""})

        middleware = CookieAuthMiddleware(app, manager, provider)
        await middleware._http.aclose()
        gate = asyncio.Event()
        started = asyncio.Event()
        calls = 0

        async def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            started.set()
            await gate.wait()
            return httpx.Response(
                200,
                json={
                    "access_token": "opaque",
                    "refresh_token": "rotated-refresh",
                    "id_token": _JWT,
                    "expires_in": 3600,
                    "refresh_expires_in": 7200,
                },
            )

        middleware._http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
        encrypted = manager.encrypt("shared-refresh")
        scope = _scope((b"cookie", f"{COOKIE_REFRESH_NAME}={encrypted}".encode()))

        async def invoke() -> list[str]:
            sent: list[dict[str, Any]] = []

            async def send(message: dict[str, Any]) -> None:
                sent.append(message)

            await middleware(scope, _receive, send)
            return [
                value.decode()
                for message in sent
                if message["type"] == "http.response.start"
                for key, value in message.get("headers", [])
                if key.lower() == b"set-cookie"
            ]

        try:
            first = asyncio.create_task(invoke())
            await started.wait()
            second = asyncio.create_task(invoke())
            await asyncio.sleep(0)
            gate.set()
            results = await asyncio.gather(first, second)
            assert calls == 1
            assert observed_authorizations == [f"Bearer {_JWT}", f"Bearer {_JWT}"]
            for set_cookies in results:
                assert len(set_cookies) == 2
                refresh_cookie = next(value for value in set_cookies if value.startswith(f"{COOKIE_REFRESH_NAME}="))
                encrypted_refresh = refresh_cookie.split(";", 1)[0].split("=", 1)[1]
                assert manager.decrypt(encrypted_refresh) == "rotated-refresh"
        finally:
            await middleware.close()
            await provider.close()

    asyncio.run(run())


class _TestProvider(OIDCProvider):
    def __init__(self, token_endpoint: str) -> None:
        super().__init__("client-id", "client-secret", "https://issuer.example.com", "openid")
        self._discovery = Discovery(issuer=self.issuer, token_endpoint=token_endpoint)
        self.validation_attempts: list[str] = []

    async def validate_token(self, token_str: str) -> Claims:
        self.validation_attempts.append(token_str)
        if token_str != _JWT:
            raise ValueError("token expired")
        return Claims(
            iss=self.issuer,
            sub="user-1",
            aud=[self.client_id],
            name="User One",
            email="user-1@example.com",
            project_id="project-1",
            groups=["users"],
        )


def _provider(token_endpoint: str) -> _TestProvider:
    return _TestProvider(token_endpoint)


async def _unreachable_app(scope: dict[str, Any], receive: Any, send: Send) -> None:
    raise AssertionError("test app should have been replaced")


def test_token_and_logout_paths_bypass_cookie_refresh() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://issuer.example.com/token")
        calls = 0

        async def handler(request: httpx.Request) -> httpx.Response:
            nonlocal calls
            calls += 1
            return httpx.Response(500)

        async def app(inner_scope: dict[str, Any], receive: Any, send: Send) -> None:
            await send(
                {
                    "type": "http.response.start",
                    "status": 200,
                    "headers": [(b"set-cookie", b"handler-cookie=fresh")],
                }
            )
            await send({"type": "http.response.body", "body": b""})

        middleware = CookieAuthMiddleware(app, manager, provider)
        await middleware._http.aclose()
        middleware._http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
        encrypted = manager.encrypt("stale-refresh")
        try:
            for path in ("/auth.v1.AuthService/Token", "/auth.v1.AuthService/Logout"):
                sent: list[dict[str, Any]] = []
                send = _capture_messages(sent)

                scope = _scope((b"cookie", f"{COOKIE_REFRESH_NAME}={encrypted}".encode()))
                scope["path"] = path
                await middleware(scope, _receive, send)
                set_cookies = [
                    value.decode()
                    for message in sent
                    if message["type"] == "http.response.start"
                    for key, value in message.get("headers", [])
                    if key.lower() == b"set-cookie"
                ]
                assert set_cookies == ["handler-cookie=fresh"]
            assert calls == 0
        finally:
            await middleware.close()
            await provider.close()

    asyncio.run(run())


def test_close_cancels_and_removes_inflight_refresh() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://issuer.example.com/token")
        middleware = CookieAuthMiddleware(_unreachable_app, manager, provider)
        await middleware._http.aclose()
        started = asyncio.Event()

        async def handler(request: httpx.Request) -> httpx.Response:
            started.set()
            await asyncio.Event().wait()
            raise AssertionError("unreachable")

        middleware._http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
        waiter = asyncio.create_task(middleware._refresh_singleflight("sensitive-refresh-token"))
        await started.wait()
        await middleware.close()
        try:
            await waiter
        except asyncio.CancelledError:
            pass
        else:
            raise AssertionError("in-flight refresh waiter was not cancelled")
        assert middleware._refresh_tasks == {}
        await provider.close()

    asyncio.run(run())


def test_token_cookie_falls_back_from_opaque_id_to_jwt_access_token() -> None:
    fixture = _fixture()
    manager = CookieManager("true", _key(fixture["primary_key"]))
    access_token = _JWT
    cookie = manager.build_token_cookie(
        "opaque-id-token",
        access_token,
        fixture["host"],
        fixture["expires_in"],
        secure=True,
    )
    assert cookie is not None
    encrypted = cookie.split(";", 1)[0].split("=", 1)[1]
    assert manager.decrypt(encrypted) == access_token
    assert (
        manager.build_token_cookie(
            "opaque-id-token",
            "opaque-access-token",
            fixture["host"],
            fixture["expires_in"],
            secure=True,
        )
        is None
    )


def test_native_grpc_content_type_bypasses_cookie_injection() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://unused.example.com/token")
        middleware = CookieAuthMiddleware(_unreachable_app, manager, provider)
        try:
            encrypted = manager.encrypt(_JWT)
            authorization, set_cookies = await _invoke(
                middleware,
                _scope(
                    (b"content-type", b"application/grpc+proto"),
                    (b"cookie", f"{COOKIE_TOKEN_NAME}={encrypted}".encode()),
                ),
            )
            assert authorization == ""
            assert set_cookies == []
        finally:
            await middleware.close()
            await provider.close()

    asyncio.run(run())


def test_valid_token_cookie_reaches_protected_connect_handler() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://unused.example.com/token")
        auth_service = AuthService(provider)
        connect_app = build_connect_app(_rpcs(auth_service, provider), (AuthInterceptor(provider),))
        assert connect_app is not None
        middleware = CookieAuthMiddleware(connect_app, manager, provider)
        try:
            async with httpx.AsyncClient(
                transport=httpx.ASGITransport(app=middleware),
                base_url="https://api.example.com",
                cookies={COOKIE_TOKEN_NAME: manager.encrypt(_JWT)},
            ) as client:
                response = await client.post(
                    "/auth.v1.AuthService/GetUserInfo",
                    headers={"content-type": "application/json", "connect-protocol-version": "1"},
                    content="{}",
                )

            assert response.status_code == 200
            assert response.json()["sub"] == "user-1"
            # Cookie middleware validates; the interceptor and GetUserInfo reuse its result.
            assert provider.validation_attempts == [_JWT]
        finally:
            await middleware.close()
            await auth_service.close()
            await provider.close()

    asyncio.run(run())


def test_invalid_token_cookie_refreshes_before_protected_connect_handler() -> None:
    async def run() -> None:
        fixture = _fixture()
        manager = CookieManager("true", _key(fixture["primary_key"]))
        provider = _provider("https://issuer.example.com/token")
        auth_service = AuthService(provider)
        connect_app = build_connect_app(_rpcs(auth_service, provider), (AuthInterceptor(provider),))
        assert connect_app is not None
        middleware = CookieAuthMiddleware(connect_app, manager, provider)
        await middleware._http.aclose()
        refresh_requests: list[httpx.Request] = []

        def refresh(request: httpx.Request) -> httpx.Response:
            refresh_requests.append(request)
            return httpx.Response(
                200,
                json={
                    "access_token": "opaque",
                    "refresh_token": "rotated-refresh",
                    "id_token": _JWT,
                    "expires_in": 3600,
                    "refresh_expires_in": 7200,
                },
            )

        middleware._http = httpx.AsyncClient(transport=httpx.MockTransport(refresh))
        invalid_token = "eyJhbGciOiJSUzI1NiJ9.eyJleHAiOjF9.signature"
        try:
            async with httpx.AsyncClient(
                transport=httpx.ASGITransport(app=middleware),
                base_url="https://api.example.com",
                cookies={
                    COOKIE_TOKEN_NAME: manager.encrypt(invalid_token),
                    COOKIE_REFRESH_NAME: manager.encrypt("refresh-token"),
                },
            ) as client:
                response = await client.post(
                    "/auth.v1.AuthService/GetUserInfo",
                    headers={"content-type": "application/json", "connect-protocol-version": "1"},
                    content="{}",
                )

            assert response.status_code == 200
            assert response.json()["sub"] == "user-1"
            assert len(refresh_requests) == 1
            assert "grant_type=refresh_token" in refresh_requests[0].content.decode()
            # The stale cookie once, then the refreshed token once (interceptor; GetUserInfo reuses it).
            assert provider.validation_attempts == [invalid_token, _JWT]
            set_cookies = response.headers.get_list("set-cookie")
            assert len(set_cookies) == 2
            assert any(value.startswith(f"{COOKIE_REFRESH_NAME}=") for value in set_cookies)
            assert any(value.startswith(f"{COOKIE_TOKEN_NAME}=") for value in set_cookies)
        finally:
            await middleware.close()
            await auth_service.close()
            await provider.close()

    asyncio.run(run())
