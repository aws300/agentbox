from __future__ import annotations

import asyncio
import base64
import json
from pathlib import Path
from typing import Any, cast

import httpx
from connectrpc.method import IdempotencyLevel, MethodInfo, StreamType
from connectrpc.request import Headers, RequestContext

from app.server.cookies import CookieManager
from app.services.auth_service import AuthService
from auth.v1 import auth_pb2
from infra.oidc import Discovery, OIDCProvider

_CONTRACT_PATH = Path(__file__).parents[2] / "contracts" / "cookie-session-cases.json"
_JWT = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLTEifQ.signature"


def _manager() -> CookieManager:
    fixture = cast(dict[str, Any], json.loads(_CONTRACT_PATH.read_text()))
    encoded = cast(str, fixture["primary_key"])
    key = base64.urlsafe_b64decode(encoded + "=" * (-len(encoded) % 4))
    return CookieManager("true", key)


def _provider() -> OIDCProvider:
    provider = OIDCProvider("client-id", "client-secret", "https://issuer.example.com", "openid")
    provider._discovery = Discovery(
        issuer=provider.issuer,
        token_endpoint="https://issuer.example.com/token",
        end_session_endpoint="https://issuer.example.com/logout",
    )
    return provider


def _context(
    name: str,
    request_type: type,
    response_type: type,
    *,
    content_type: str = "",
) -> RequestContext[Any, Any]:
    headers = {"host": "api.example.com", "x-forwarded-proto": "https"}
    if content_type:
        headers["content-type"] = content_type
    return RequestContext(
        method=MethodInfo(
            name=name,
            service_name="auth.v1.AuthService",
            input=request_type,
            output=response_type,
            idempotency_level=IdempotencyLevel.UNKNOWN,
            stream_type=StreamType.UNARY,
        ),
        http_method="POST",
        request_headers=Headers(headers),
        server_address="api.example.com:443",
    )


def _transport() -> httpx.MockTransport:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            json={
                "token_type": "Bearer",
                "access_token": "access-token",
                "refresh_token": "refresh-token",
                "expires_in": 3600,
                "refresh_expires_in": 7200,
                "id_token": _JWT,
                "sub": "user-1",
            },
        )

    return httpx.MockTransport(handler)


def test_connect_token_hides_body_and_logout_clears_cookies() -> None:
    async def run() -> None:
        provider = _provider()
        service = AuthService(provider, _manager())
        await service._http.aclose()
        service._http = httpx.AsyncClient(transport=_transport())
        token_context = _context("Token", auth_pb2.TokenRequest, auth_pb2.TokenResponse)
        try:
            response = await service.token(
                auth_pb2.TokenRequest(
                    grant_type="authorization_code",
                    code="code",
                    redirect_uri="https://app.example.com/callback",
                    code_verifier="verifier",
                ),
                token_context,
            )
            assert response.token_type == "Bearer"
            assert response.expires_in == 3600
            assert response.sub == "user-1"
            assert response.access_token == ""
            assert response.refresh_token == ""
            assert response.id_token == ""
            token_cookies = token_context.response_headers.getall("set-cookie")
            assert len(token_cookies) == 2

            logout_context = _context("Logout", auth_pb2.LogoutRequest, auth_pb2.LogoutResponse)
            logout = await service.logout(
                auth_pb2.LogoutRequest(redirect_uri="https://app.example.com"),
                logout_context,
            )
            assert logout.logout_url.startswith("https://issuer.example.com/logout?")
            clear_cookies = logout_context.response_headers.getall("set-cookie")
            assert len(clear_cookies) == 2
            assert all("Max-Age=0" in value for value in clear_cookies)
        finally:
            await service.close()
            await provider.close()

    asyncio.run(run())


def test_non_cookie_and_native_grpc_token_bodies_remain_unchanged() -> None:
    async def run() -> None:
        provider = _provider()
        service = AuthService(provider)
        await service._http.aclose()
        service._http = httpx.AsyncClient(transport=_transport())
        request = auth_pb2.TokenRequest(
            grant_type="authorization_code",
            code="code",
            redirect_uri="https://app.example.com/callback",
            code_verifier="verifier",
        )
        context = _context("Token", auth_pb2.TokenRequest, auth_pb2.TokenResponse)
        try:
            connect_response = await service.token(request, context)
            assert connect_response.access_token == "access-token"
            assert connect_response.refresh_token == "refresh-token"
            assert connect_response.id_token == _JWT
            assert context.response_headers.getall("set-cookie") == ()

            cookie_service = AuthService(provider, _manager())
            await cookie_service._http.aclose()
            cookie_service._http = httpx.AsyncClient(transport=_transport())
            try:
                grpc_response = await cookie_service.Token(request, _UnusedGrpcContext())
                assert grpc_response is not None
                assert grpc_response.access_token == "access-token"
                assert grpc_response.refresh_token == "refresh-token"
                assert grpc_response.id_token == _JWT

                asgi_grpc_context = _context(
                    "Token",
                    auth_pb2.TokenRequest,
                    auth_pb2.TokenResponse,
                    content_type="application/grpc+proto",
                )
                asgi_grpc_response = await cookie_service.token(request, asgi_grpc_context)
                assert asgi_grpc_response.access_token == "access-token"
                assert asgi_grpc_response.refresh_token == "refresh-token"
                assert asgi_grpc_response.id_token == _JWT
                assert asgi_grpc_context.response_headers.getall("set-cookie") == ()

                asgi_logout_context = _context(
                    "Logout",
                    auth_pb2.LogoutRequest,
                    auth_pb2.LogoutResponse,
                    content_type="application/grpc+proto",
                )
                await cookie_service.logout(
                    auth_pb2.LogoutRequest(redirect_uri="https://app.example.com"),
                    asgi_logout_context,
                )
                assert asgi_logout_context.response_headers.getall("set-cookie") == ()
            finally:
                await cookie_service.close()
        finally:
            await service.close()
            await provider.close()

    asyncio.run(run())


class _UnusedGrpcContext:
    async def abort(self, code: Any, details: str) -> None:
        raise AssertionError(f"unexpected abort: {code}: {details}")
