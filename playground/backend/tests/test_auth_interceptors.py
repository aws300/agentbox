from __future__ import annotations

import asyncio
from types import SimpleNamespace
from unittest.mock import patch

import grpc
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.method import IdempotencyLevel, MethodInfo, StreamType
from connectrpc.request import Headers, RequestContext

from app.server.auth_interceptors import AuthInterceptor, make_grpc_auth_interceptor
from app.services.auth_service import AuthService
from auth.v1 import auth_pb2, auth_pb2_grpc


def test_connect_auth_injects_cookie_derived_identity_into_access_log_context() -> None:
    async def run() -> None:
        provider = SimpleNamespace(
            client_id="client-id",
            validate_token=_validate_token,
            authorize=lambda claims: None,
        )
        interceptor = AuthInterceptor(provider)
        context = RequestContext(
            method=MethodInfo(
                name="GetUserInfo",
                service_name="auth.v1.AuthService",
                input=auth_pb2.GetUserInfoRequest,
                output=auth_pb2.UserInfo,
                idempotency_level=IdempotencyLevel.UNKNOWN,
                stream_type=StreamType.UNARY,
            ),
            http_method="POST",
            request_headers=Headers({"authorization": "Bearer cookie-token"}),
        )

        async def call_next(request: auth_pb2.GetUserInfoRequest, ctx: RequestContext) -> auth_pb2.UserInfo:
            return auth_pb2.UserInfo(sub="user-1")

        with patch("app.server.admission.inject") as inject:
            response = await interceptor.intercept_unary(call_next, auth_pb2.GetUserInfoRequest(), context)

        assert response.sub == "user-1"
        inject.assert_called_once_with(user_id="user-1", client_id="client-id")

    asyncio.run(run())


async def _validate_token(token: str) -> SimpleNamespace:
    assert token == "cookie-token"
    return SimpleNamespace(sub="user-1")


def test_unexpected_validation_error_is_internal_for_connect_and_native_grpc() -> None:
    async def run() -> None:
        provider = SimpleNamespace(
            client_id="client-id",
            validate_token=_raise_validation_error,
        )
        interceptor = AuthInterceptor(provider)
        context = RequestContext(
            method=MethodInfo(
                name="GetUserInfo",
                service_name="auth.v1.AuthService",
                input=auth_pb2.GetUserInfoRequest,
                output=auth_pb2.UserInfo,
                idempotency_level=IdempotencyLevel.UNKNOWN,
                stream_type=StreamType.UNARY,
            ),
            http_method="POST",
            request_headers=Headers({"authorization": "Bearer token"}),
        )

        async def unreachable(request: auth_pb2.GetUserInfoRequest, ctx: RequestContext) -> auth_pb2.UserInfo:
            raise AssertionError("validation failure must not reach the service")

        try:
            await interceptor.intercept_unary(unreachable, auth_pb2.GetUserInfoRequest(), context)
        except ConnectError as exc:
            assert exc.code == Code.INTERNAL
        else:
            raise AssertionError("Connect validation exception escaped status mapping")

        service = AuthService(provider)
        server = grpc.aio.server(interceptors=[make_grpc_auth_interceptor(provider)])
        auth_pb2_grpc.add_AuthServiceServicer_to_server(service, server)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        try:
            async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
                stub = auth_pb2_grpc.AuthServiceStub(channel)
                try:
                    await stub.GetUserInfo(
                        auth_pb2.GetUserInfoRequest(),
                        metadata=(("authorization", "Bearer token"),),
                    )
                except grpc.aio.AioRpcError as exc:
                    assert exc.code() == grpc.StatusCode.INTERNAL
                    assert exc.details() == "validate token: unexpected failure"
                else:
                    raise AssertionError("native gRPC validation exception escaped status mapping")
        finally:
            await server.stop(grace=None)
            await service.close()

    asyncio.run(run())


async def _raise_validation_error(token: str) -> None:
    raise RuntimeError("unexpected failure")
