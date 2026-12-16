"""``contracts/oidc-access-rule-cases.json`` plus the 401-before-403 split."""

from __future__ import annotations

import asyncio
import base64
import json
import time
from pathlib import Path
from typing import Any, cast
from urllib.parse import parse_qsl

import grpc
import pytest
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.method import IdempotencyLevel, MethodInfo, StreamType
from connectrpc.request import Headers, RequestContext
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding, rsa

from app.server.auth_interceptors import AuthInterceptor, make_grpc_auth_interceptor
from app.services.auth_service import AuthService
from auth.v1 import auth_pb2, auth_pb2_grpc
from infra.oidc import AccessDeniedError, AccessPolicy, Discovery, EmptyAccessRuleError, OIDCProvider

_CONTRACT = cast(
    dict[str, Any],
    json.loads((Path(__file__).parents[2] / "contracts" / "oidc-access-rule-cases.json").read_text()),
)
_ISSUER = "https://test-issuer.example.com"
_KID = "access-contract-key"


def _policy(query: str) -> AccessPolicy:
    return AccessPolicy.parse(parse_qsl(query, keep_blank_values=True))


@pytest.mark.parametrize("case", _CONTRACT["parse_cases"], ids=lambda c: c["name"])
def test_parse_contract(case: dict[str, Any]) -> None:
    if case.get("error"):
        with pytest.raises(EmptyAccessRuleError):
            _policy(case["query"])
        return
    rules = [{"path": rule.path, "values": list(rule.values)} for rule in _policy(case["query"]).rules]
    assert rules == case["rules"]


@pytest.mark.parametrize("case", _CONTRACT["allow_cases"], ids=lambda c: c["name"])
def test_allow_contract(case: dict[str, Any]) -> None:
    policy = _policy(case["query"])
    claims = cast(dict[str, Any], json.loads(case["claims"]))
    if case["allow"]:
        policy.allow(claims)
    else:
        with pytest.raises(AccessDeniedError):
            policy.allow(claims)


def test_from_dsn_parses_rules_and_rejects_empty_rule() -> None:
    provider = OIDCProvider.from_dsn("oidc://cid:@auth.example.com?scope=offline%20openid&groups=labs%20admin")
    assert [(r.path, r.values) for r in provider.access.rules] == [("groups", ("labs", "admin"))]
    assert provider.scopes == "offline openid"
    with pytest.raises(EmptyAccessRuleError):
        OIDCProvider.from_dsn("oidc://cid:@auth.example.com?groups=")


def _b64(value: object) -> str:
    return base64.urlsafe_b64encode(json.dumps(value).encode()).rstrip(b"=").decode()


def _token(key: rsa.RSAPrivateKey, groups: object, exp_offset: int) -> str:
    claims = {"iss": _ISSUER, "aud": "test-client", "sub": "u1", "exp": int(time.time()) + exp_offset, "groups": groups}
    signing_input = f"{_b64({'alg': 'RS256', 'kid': _KID})}.{_b64(claims)}"
    signature = key.sign(signing_input.encode(), padding.PKCS1v15(), hashes.SHA256())
    return f"{signing_input}.{base64.urlsafe_b64encode(signature).rstrip(b'=').decode()}"


def test_denied_is_403_and_expired_is_401_on_connect_and_grpc() -> None:
    async def run() -> None:
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        provider = OIDCProvider("test-client", "", _ISSUER, "openid", access=_policy("groups=labs%20admin"))
        provider._discovery = Discovery(issuer=_ISSUER)
        provider._keys = {_KID: key.public_key()}
        interceptor = AuthInterceptor(provider)

        async def call_next(request: auth_pb2.GetUserInfoRequest, ctx: RequestContext[Any, Any]) -> auth_pb2.UserInfo:
            return auth_pb2.UserInfo(sub="u1")

        async def connect_code(token: str) -> Code | None:
            ctx: RequestContext[Any, Any] = RequestContext(
                method=MethodInfo(
                    name="GetUserInfo",
                    service_name="auth.v1.AuthService",
                    input=auth_pb2.GetUserInfoRequest,
                    output=auth_pb2.UserInfo,
                    idempotency_level=IdempotencyLevel.UNKNOWN,
                    stream_type=StreamType.UNARY,
                ),
                http_method="POST",
                request_headers=Headers({"authorization": f"Bearer {token}"}),
            )
            try:
                await interceptor.intercept_unary(call_next, auth_pb2.GetUserInfoRequest(), ctx)
            except ConnectError as exc:
                return exc.code
            return None

        allowed, denied, expired = (
            _token(key, ["users", "admin"], 3600),
            _token(key, "users", 3600),
            _token(key, "users", -3600),
        )
        assert await connect_code(allowed) is None
        assert await connect_code(denied) == Code.PERMISSION_DENIED
        assert await connect_code(expired) == Code.UNAUTHENTICATED

        service = AuthService(provider)
        server = grpc.aio.server(interceptors=[make_grpc_auth_interceptor(provider)])
        auth_pb2_grpc.add_AuthServiceServicer_to_server(service, server)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        try:
            async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
                stub = auth_pb2_grpc.AuthServiceStub(channel)
                info = await stub.GetUserInfo(
                    auth_pb2.GetUserInfoRequest(), metadata=(("authorization", f"Bearer {allowed}"),)
                )
                assert list(info.groups) == ["users", "admin"]
                for token, want in (
                    (denied, grpc.StatusCode.PERMISSION_DENIED),
                    (expired, grpc.StatusCode.UNAUTHENTICATED),
                ):
                    with pytest.raises(grpc.aio.AioRpcError) as err:
                        await stub.GetUserInfo(
                            auth_pb2.GetUserInfoRequest(), metadata=(("authorization", f"Bearer {token}"),)
                        )
                    assert err.value.code() == want
        finally:
            await server.stop(grace=None)
            await service.close()

    asyncio.run(run())
