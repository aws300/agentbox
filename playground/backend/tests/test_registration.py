"""Descriptor-derived registration: nothing is listed by hand, nothing is left unprotected."""

from __future__ import annotations

import asyncio

import grpc
import pytest
from connectrpc.method import StreamType
from google.protobuf import descriptor_pb2, descriptor_pool

from app.server.auth_interceptors import PUBLIC_METHODS, AuthInterceptor
from app.server.grpc_server import build_grpc_server
from app.server.rpc import Service, connect_endpoints, grpc_handlers, resolve
from auth.v1 import auth_pb2, auth_pb2_grpc
from playground.v1 import playground_pb2, playground_pb2_grpc
from support import make_stack, token_for

_FILES = (auth_pb2, playground_pb2)


def _declared_paths() -> set[str]:
    return {
        f"/{service.full_name}/{method.name}"
        for module in _FILES
        for service in module.DESCRIPTOR.services_by_name.values()
        for method in service.methods
    }


def test_every_declared_rpc_is_served_on_both_transports() -> None:
    stack = make_stack()
    assert {rpc.path for rpc in stack.rpcs} == _declared_paths()
    assert set(connect_endpoints(stack.rpcs)) == _declared_paths()
    handlers = grpc_handlers(stack.rpcs)
    assert len(handlers) == sum(len(module.DESCRIPTOR.services_by_name) for module in _FILES)


def test_chat_is_registered_as_a_server_stream() -> None:
    stack = make_stack()
    chat = next(rpc for rpc in stack.rpcs if rpc.info.name == "Chat")
    assert chat.info.stream_type is StreamType.SERVER_STREAM
    # PlaygroundService has one method per RPC; native gRPC is derived, not hand-written.
    service = "playground.v1.PlaygroundService"
    assert all(rpc.native_grpc is None for rpc in stack.rpcs if rpc.info.service_name == service)


def test_public_methods_exist() -> None:
    assert _declared_paths() >= PUBLIC_METHODS, "PUBLIC_METHODS names an RPC that no proto declares"


def test_unimplemented_rpc_fails_at_startup() -> None:
    class Incomplete:
        async def list_scenarios(self) -> None: ...

    with pytest.raises(NotImplementedError, match=r"Incomplete\.chat"):
        resolve([Service(playground_pb2.DESCRIPTOR.services_by_name["PlaygroundService"], Incomplete())])


def test_rpc_kinds_the_interceptors_do_not_cover_are_refused() -> None:
    """A client-streaming RPC would skip the Connect interceptor, so it must not register."""
    file = descriptor_pb2.FileDescriptorProto(name="unsupported/v1/upload.proto", package="unsupported.v1")
    file.message_type.add(name="Chunk")
    service = file.service.add(name="UploadService")
    service.method.add(
        name="Upload", input_type=".unsupported.v1.Chunk", output_type=".unsupported.v1.Chunk", client_streaming=True
    )
    descriptor = descriptor_pool.Default().Add(file).services_by_name["UploadService"]

    class Upload:
        async def upload(self) -> None: ...

    with pytest.raises(NotImplementedError, match="client-streaming"):
        resolve([Service(descriptor, Upload())])
    # The refusal above is what makes this safe: connectrpc skips interceptors by method name,
    # and client streams are the one kind AuthInterceptor has no method for. (Bidirectional
    # streams are covered: the platform's own reflection service is one.)
    assert not hasattr(AuthInterceptor, "intercept_client_stream")
    assert hasattr(AuthInterceptor, "intercept_bidi_stream")


def test_auth_is_served_on_native_grpc_through_the_registry() -> None:
    """AuthService keeps its PascalCase gRPC methods; the registry must route to them."""

    async def run() -> None:
        stack = make_stack()
        server = build_grpc_server(stack.rpcs, stack.provider, stack.health)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        metadata = (("authorization", f"Bearer {token_for('alice')}"),)
        try:
            async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
                user = await auth_pb2_grpc.AuthServiceStub(channel).GetUserInfo(
                    auth_pb2.GetUserInfoRequest(), metadata=metadata
                )
                assert user.sub == "alice"
                # Public RPC: reachable without credentials.
                authorize = await auth_pb2_grpc.AuthServiceStub(channel).Authorize(
                    auth_pb2.AuthorizeRequest(redirect_uri="https://app.example.com/cb", code_challenge="c", state="s")
                )
                assert "client_id=test-client" in authorize.authorize_url
                with pytest.raises(grpc.aio.AioRpcError) as unauthenticated:
                    await playground_pb2_grpc.PlaygroundServiceStub(channel).ListScenarios(
                        playground_pb2.ListScenariosRequest()
                    )
                assert unauthenticated.value.code() == grpc.StatusCode.UNAUTHENTICATED
        finally:
            await server.stop(grace=None)
            await stack.close()

    asyncio.run(run())
