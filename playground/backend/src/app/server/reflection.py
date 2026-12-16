"""gRPC server reflection, opt-in with ``apis.reflection`` (contracts/reflection.md).

Both versions (``grpc.reflection.v1`` and ``v1alpha``) are served on both ports by the
official ``grpcio-reflection`` servicer over the default descriptor pool, which holds the
generated stubs and everything they import. On the gRPC port it is an ordinary
bidirectional-streaming handler; on the HTTP port it is a bidirectional Connect endpoint,
which a gRPC client reaches over cleartext HTTP/2. Either way the call passes the same
interceptors as every RPC: it is authenticated, rate limited and ended when the server
drains.

``grpcio-reflection`` only ships the v1alpha messages. The two versions are the same on
the wire (v1 is v1alpha renamed), so v1 is served with the v1alpha message classes.
"""

from __future__ import annotations

from collections.abc import AsyncIterator, Iterable

from connectrpc.method import IdempotencyLevel, MethodInfo, StreamType
from grpc_reflection.v1alpha import reflection_pb2
from grpc_reflection.v1alpha._async import ReflectionServicer

from app.server.rpc import Context, Rpc

HEALTH_SERVICE = "grpc.health.v1.Health"
REFLECTION_SERVICES = ("grpc.reflection.v1.ServerReflection", "grpc.reflection.v1alpha.ServerReflection")
_METHOD = "ServerReflectionInfo"


class _Servicer(ReflectionServicer):  # type: ignore[misc]
    """The official servicer, plus method symbols.

    ``file_containing_symbol`` may name a method (``pkg.Service.Method``); grpcurl and the
    contract cases do. The Python descriptor pool does not find a file by a method name,
    so that one case is answered through the method's service.
    """

    def _file_containing_symbol(
        self, request: reflection_pb2.ServerReflectionRequest, fully_qualified_name: str
    ) -> reflection_pb2.ServerReflectionResponse:
        response: reflection_pb2.ServerReflectionResponse = super()._file_containing_symbol(
            request, fully_qualified_name
        )
        service_name, _, method_name = fully_qualified_name.rpartition(".")
        if response.HasField("error_response") and service_name:
            try:
                service = self._pool.FindServiceByName(service_name)
            except KeyError:
                return response
            if method_name in service.methods_by_name:
                response = super()._file_containing_symbol(request, service_name)
        return response


def reflection_rpcs(service_names: Iterable[str]) -> list[Rpc]:
    """The reflection RPCs, describing ``service_names`` and the health service."""
    # Only names whose files are in the descriptor pool are listed: a tool that lists a
    # service must be able to describe it.
    import grpc_health.v1.health_pb2  # noqa: F401 - registers grpc.health.v1 in the pool

    servicer = _Servicer([*service_names, HEALTH_SERVICE, REFLECTION_SERVICES[1]])

    async def server_reflection_info(
        requests: AsyncIterator[reflection_pb2.ServerReflectionRequest], ctx: Context
    ) -> AsyncIterator[reflection_pb2.ServerReflectionResponse]:
        # One answer per request, as each arrives; an unknown symbol is an error_response
        # inside the stream, not a failed call.
        async for response in servicer.ServerReflectionInfo(requests, None):
            yield response

    return [
        Rpc(
            info=MethodInfo(
                name=_METHOD,
                service_name=service_name,
                input=reflection_pb2.ServerReflectionRequest,
                output=reflection_pb2.ServerReflectionResponse,
                idempotency_level=IdempotencyLevel.UNKNOWN,
                stream_type=StreamType.BIDI_STREAM,
            ),
            handler=server_reflection_info,
            native_grpc=None,
        )
        for service_name in REFLECTION_SERVICES
    ]
