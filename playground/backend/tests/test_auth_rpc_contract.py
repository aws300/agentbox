from __future__ import annotations

import asyncio
import base64
import json
import time
from pathlib import Path
from typing import Any, cast
from unittest.mock import patch
from urllib.parse import parse_qs, urlparse

import grpc
import httpx
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.method import IdempotencyLevel, MethodInfo, StreamType
from connectrpc.request import Headers, RequestContext
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding, rsa

from app.server.cookies import CookieManager
from app.services.auth_service import AuthService
from auth.v1 import auth_pb2
from infra.oidc import Discovery, OIDCProvider

_CONTRACT_PATH = Path(__file__).parents[2] / "contracts" / "auth-rpc-cases.json"
_CONTRACT = cast(dict[str, Any], json.loads(_CONTRACT_PATH.read_text()))


def _context(name: str, request_type: type, response_type: type) -> RequestContext[Any, Any]:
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
        request_headers=Headers({"host": "api.example.com", "x-forwarded-proto": "https"}),
        server_address="api.example.com:443",
    )


def _provider(*, with_logout: bool = True) -> OIDCProvider:
    provider = OIDCProvider(
        cast(str, _CONTRACT["client_id"]),
        cast(str, _CONTRACT["client_secret"]),
        cast(str, _CONTRACT["issuer"]),
        cast(str, _CONTRACT["scope"]),
    )
    provider._discovery = Discovery(
        issuer=provider.issuer,
        authorization_endpoint=cast(str, _CONTRACT["authorization_endpoint"]),
        token_endpoint="https://issuer.example.com/token",
        end_session_endpoint=f"{provider.issuer}/logout" if with_logout else "",
    )
    return provider


def _token_request(grant_type: str = "") -> auth_pb2.TokenRequest:
    definition = cast(dict[str, Any], _CONTRACT["token_request"])
    return auth_pb2.TokenRequest(
        grant_type=grant_type or cast(str, definition["grant_type"]),
        code=cast(str, definition["code"]),
        redirect_uri=cast(str, definition["redirect_uri"]),
        code_verifier=cast(str, definition["code_verifier"]),
    )


def _logout_request() -> auth_pb2.LogoutRequest:
    definition = cast(dict[str, Any], _CONTRACT["logout_request"])
    return auth_pb2.LogoutRequest(
        redirect_uri=cast(str, definition["redirect_uri"]),
        id_token_hint=cast(str, definition["id_token_hint"]),
    )


class _FakeGrpcContext:
    def __init__(self, metadata: tuple[tuple[str, str], ...] = ()) -> None:
        self.code: grpc.StatusCode | None = None
        self.details = ""
        self._metadata = metadata

    async def abort(self, code: grpc.StatusCode, details: str) -> None:
        self.code = code
        self.details = details

    def invocation_metadata(self) -> tuple[tuple[str, str], ...]:
        return self._metadata


async def _connect_error(service: AuthService, case: dict[str, Any]) -> Code:
    method = cast(str, case["method"])
    try:
        if method == "Authorize":
            await service.authorize(
                auth_pb2.AuthorizeRequest(),
                _context("Authorize", auth_pb2.AuthorizeRequest, auth_pb2.AuthorizeResponse),
            )
        elif method == "Token":
            await service.token(
                _token_request(cast(str, case.get("grant_type", ""))),
                _context("Token", auth_pb2.TokenRequest, auth_pb2.TokenResponse),
            )
        elif method == "Logout":
            await service.logout(
                _logout_request(),
                _context("Logout", auth_pb2.LogoutRequest, auth_pb2.LogoutResponse),
            )
        else:
            raise AssertionError(f"unknown AuthService method {method!r}")
    except ConnectError as exc:
        return exc.code
    raise AssertionError(f"{case['name']} returned no Connect error")


async def _grpc_error(service: AuthService, case: dict[str, Any]) -> grpc.StatusCode:
    method = cast(str, case["method"])
    context = _FakeGrpcContext()
    if method == "Authorize":
        await service.Authorize(auth_pb2.AuthorizeRequest(), cast(Any, context))
    elif method == "Token":
        await service.Token(_token_request(cast(str, case.get("grant_type", ""))), cast(Any, context))
    elif method == "Logout":
        await service.Logout(_logout_request(), cast(Any, context))
    else:
        raise AssertionError(f"unknown AuthService method {method!r}")
    if context.code is None:
        raise AssertionError(f"{case['name']} did not abort native gRPC")
    return context.code


def _error_transport(case: dict[str, Any]) -> tuple[httpx.MockTransport, list[httpx.Request]]:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        return httpx.Response(
            cast(int, case.get("http_status", 200)),
            text=cast(str, case.get("http_body", "")),
        )

    return httpx.MockTransport(handler), requests


async def _test_guest_and_authorize() -> None:
    guest = cast(dict[str, Any], _CONTRACT["guest"])
    guest_service = AuthService()
    try:
        user = await guest_service.get_user_info(
            auth_pb2.GetUserInfoRequest(),
            _context("GetUserInfo", auth_pb2.GetUserInfoRequest, auth_pb2.UserInfo),
        )
        assert user.sub == guest["sub"]
        assert cast(list[str], guest["unimplemented_methods"]) == ["Authorize", "Token", "Logout"]
    finally:
        await guest_service.close()

    provider = _provider()
    service = AuthService(provider)
    request = cast(dict[str, Any], cast(dict[str, Any], _CONTRACT["authorize"])["request"])
    try:
        response = await service.authorize(
            auth_pb2.AuthorizeRequest(
                redirect_uri=cast(str, request["redirect_uri"]),
                code_challenge=cast(str, request["code_challenge"]),
                state=cast(str, request["state"]),
            ),
            _context("Authorize", auth_pb2.AuthorizeRequest, auth_pb2.AuthorizeResponse),
        )
        parsed = urlparse(response.authorize_url)
        assert f"{parsed.scheme}://{parsed.netloc}{parsed.path}" == _CONTRACT["authorization_endpoint"]
        actual_query = parse_qs(parsed.query)
        expected_query = cast(dict[str, str], cast(dict[str, Any], _CONTRACT["authorize"])["expected_query"])
        for name, expected in expected_query.items():
            assert actual_query[name] == [expected], name
    finally:
        await service.close()
        await provider.close()


async def _test_error_status_parity() -> None:
    for case in cast(list[dict[str, Any]], _CONTRACT["error_cases"]):
        provider_mode = cast(str, case["provider"])
        provider = (
            None if provider_mode == "guest" else _provider(with_logout=provider_mode != "configured_without_logout")
        )
        service = AuthService(provider)
        await service._http.aclose()
        transport, requests = _error_transport(case)
        service._http = httpx.AsyncClient(transport=transport)
        try:
            connect_code = await _connect_error(service, case)
            grpc_code = await _grpc_error(service, case)
            expected = cast(str, case["expected_code"])
            assert connect_code.value == expected, case["name"]
            assert grpc_code.name.lower() == expected, case["name"]
            assert connect_code.value == grpc_code.name.lower(), case["name"]
            if case["name"] == "unsupported_grant":
                assert requests == []
        finally:
            await service.close()
            if provider is not None:
                await provider.close()


def _encode_json(value: object) -> str:
    return base64.urlsafe_b64encode(json.dumps(value, separators=(",", ":")).encode()).rstrip(b"=").decode()


def _sign_token(private_key: rsa.RSAPrivateKey, claims: dict[str, object]) -> str:
    header = {"alg": "RS256", "kid": "auth-rpc-contract-key", "typ": "JWT"}
    signing_input = f"{_encode_json(header)}.{_encode_json(claims)}"
    signature = private_key.sign(signing_input.encode(), padding.PKCS1v15(), hashes.SHA256())
    return f"{signing_input}.{base64.urlsafe_b64encode(signature).rstrip(b'=').decode()}"


async def _test_user_info_mapping() -> None:
    provider = _provider()
    private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    provider._keys = {"auth-rpc-contract-key": private_key.public_key()}
    expected = cast(dict[str, Any], cast(dict[str, Any], _CONTRACT["user_info"])["claims"])
    claims: dict[str, object] = {
        "iss": cast(str, _CONTRACT["issuer"]),
        "aud": cast(str, _CONTRACT["client_id"]),
        "exp": int(time.time()) + 3600,
        "iat": int(time.time()),
        **expected,
    }
    token = _sign_token(private_key, claims)
    context = _context("GetUserInfo", auth_pb2.GetUserInfoRequest, auth_pb2.UserInfo)
    context.request_headers.add("authorization", f"Bearer {token}")
    service = AuthService(provider)
    try:
        actual = await service.get_user_info(auth_pb2.GetUserInfoRequest(), context)
        assert actual.sub == expected["sub"]
        assert actual.name == expected["name"]
        assert actual.email == expected["email"]
        assert actual.picture == expected["picture"]
        assert actual.project_id == expected["project_id"]
        assert list(actual.groups) == expected["groups"]
    finally:
        await service.close()
        await provider.close()


async def _test_cookie_semantics() -> None:
    definition = cast(dict[str, Any], _CONTRACT["cookie_semantics"])
    cookie_fixture_path = _CONTRACT_PATH.parent / cast(str, definition["fixture"])
    cookie_fixture = cast(dict[str, Any], json.loads(cookie_fixture_path.read_text()))
    encoded_key = cast(str, cookie_fixture["primary_key"])
    key = base64.urlsafe_b64decode(encoded_key + "=" * (-len(encoded_key) % 4))
    provider = _provider()
    service = AuthService(provider, CookieManager("true", key))
    token_response = cast(dict[str, Any], definition["token_response"])
    await service._http.aclose()
    service._http = httpx.AsyncClient(
        transport=httpx.MockTransport(lambda request: httpx.Response(200, json=token_response))
    )
    try:
        token_context = _context("Token", auth_pb2.TokenRequest, auth_pb2.TokenResponse)
        response = await service.token(_token_request(), token_context)
        for field in cast(list[str], definition["hidden_token_fields"]):
            assert getattr(response, field) == "", field
        visible = cast(dict[str, Any], definition["visible"])
        assert response.token_type == visible["token_type"]
        assert response.expires_in == visible["expires_in"]
        assert response.sub == visible["sub"]
        token_cookies = token_context.response_headers.getall("set-cookie")
        _assert_cookie_headers(
            token_cookies,
            cast(list[str], definition["set_cookie_names"]),
            cast(int, definition["set_cookie_count"]),
            clearing=False,
        )

        logout_context = _context("Logout", auth_pb2.LogoutRequest, auth_pb2.LogoutResponse)
        await service.logout(_logout_request(), logout_context)
        _assert_cookie_headers(
            logout_context.response_headers.getall("set-cookie"),
            cast(list[str], definition["set_cookie_names"]),
            cast(int, definition["logout_clear_count"]),
            clearing=True,
        )
    finally:
        await service.close()
        await provider.close()


def _assert_cookie_headers(headers: tuple[str, ...], names: list[str], count: int, *, clearing: bool) -> None:
    assert len(headers) == count
    for name in names:
        header = next((value for value in headers if value.startswith(f"{name}=")), None)
        assert header is not None, name
        if clearing:
            assert "Max-Age=0" in header, name


async def _run_contract() -> None:
    await _test_guest_and_authorize()
    await _test_error_status_parity()
    await _test_user_info_mapping()
    await _test_cookie_semantics()


def test_auth_rpc_shared_contract() -> None:
    asyncio.run(_run_contract())


async def _unexpected_connect_error(service: AuthService, method: str) -> ConnectError:
    try:
        if method == "GetUserInfo":
            context = _context("GetUserInfo", auth_pb2.GetUserInfoRequest, auth_pb2.UserInfo)
            context.request_headers.add("authorization", "Bearer token")
            await service.get_user_info(auth_pb2.GetUserInfoRequest(), context)
        elif method == "Authorize":
            await service.authorize(
                auth_pb2.AuthorizeRequest(),
                _context("Authorize", auth_pb2.AuthorizeRequest, auth_pb2.AuthorizeResponse),
            )
        elif method == "Token":
            await service.token(
                _token_request(),
                _context("Token", auth_pb2.TokenRequest, auth_pb2.TokenResponse),
            )
        elif method == "Logout":
            await service.logout(
                _logout_request(),
                _context("Logout", auth_pb2.LogoutRequest, auth_pb2.LogoutResponse),
            )
        else:
            raise AssertionError(f"unknown AuthService method {method!r}")
    except ConnectError as exc:
        return exc
    raise AssertionError(f"{method} leaked an unexpected Connect exception")


async def _unexpected_grpc_error(service: AuthService, method: str) -> _FakeGrpcContext:
    metadata = (("authorization", "Bearer token"),) if method == "GetUserInfo" else ()
    context = _FakeGrpcContext(metadata)
    if method == "GetUserInfo":
        await service.GetUserInfo(auth_pb2.GetUserInfoRequest(), cast(Any, context))
    elif method == "Authorize":
        await service.Authorize(auth_pb2.AuthorizeRequest(), cast(Any, context))
    elif method == "Token":
        await service.Token(_token_request(), cast(Any, context))
    elif method == "Logout":
        await service.Logout(_logout_request(), cast(Any, context))
    else:
        raise AssertionError(f"unknown AuthService method {method!r}")
    return context


async def _test_unexpected_error_status_parity() -> None:
    expected_prefix = {
        "GetUserInfo": "get user info",
        "Authorize": "authorize",
        "Token": "token",
        "Logout": "logout",
    }
    for method, prefix in expected_prefix.items():
        provider = _provider()
        service = AuthService(provider)
        patched_method = "validate_token" if method == "GetUserInfo" else "get_discovery"
        try:
            with patch.object(provider, patched_method, side_effect=RuntimeError("unexpected failure")):
                connect_error = await _unexpected_connect_error(service, method)
                grpc_context = await _unexpected_grpc_error(service, method)

            assert connect_error.code == Code.INTERNAL, method
            assert grpc_context.code == grpc.StatusCode.INTERNAL, method
            assert grpc_context.details == f"{prefix}: unexpected failure", method
        finally:
            await service.close()
            await provider.close()


def test_auth_rpc_unexpected_error_status_parity() -> None:
    asyncio.run(_test_unexpected_error_status_parity())
