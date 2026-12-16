"""Service registration derived from the generated protobuf descriptors.

A service is one class with one method per RPC, named in snake_case and written against
Connect's types, whichever transport the call arrived on:

    async def create_note(self, request: CreateNoteRequest, ctx: RequestContext) -> CreateNoteResponse
    def watch_notes(self, request: WatchNotesRequest, ctx: RequestContext) -> AsyncIterator[WatchNotesResponse]

and it reports failures by raising ``ConnectError`` (see ``rpc_error``). Everything else
comes from the descriptor: paths, message classes, streaming kind, the Connect endpoint, the
native gRPC handler and, for an RPC with a ``google.api.http`` annotation, the REST route
(rest.py). A method missing from the class is a startup error.

Escape hatch: when the class also defines the RPC under its proto name (``Token``), native
gRPC calls that method with the raw ``grpc.aio`` context instead. AuthService and
IRSAService predate this module and still do.
"""

from __future__ import annotations

import re
from collections.abc import AsyncIterator, Awaitable, Callable, Sequence
from contextlib import asynccontextmanager
from dataclasses import dataclass
from typing import Any, NoReturn

import grpc
import grpc.aio
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.method import IdempotencyLevel, MethodInfo, StreamType
from connectrpc.request import Headers, RequestContext
from connectrpc.server import Endpoint
from google.protobuf import any_pb2, descriptor_pb2
from google.protobuf.descriptor import MethodDescriptor, ServiceDescriptor
from google.protobuf.message import Message
from google.protobuf.message_factory import GetMessageClass
from google.rpc import error_details_pb2, status_pb2
from protobuf.wkt import Any as ErrorDetailAny

type Context = RequestContext[Any, Any]
type GrpcContext = grpc.aio.ServicerContext[Any, Any]

GRPC_STATUS: dict[Code, grpc.StatusCode] = {
    code: grpc.StatusCode["CANCELLED" if code is Code.CANCELED else code.name] for code in Code
}

_IDEMPOTENCY = {
    descriptor_pb2.MethodOptions.NO_SIDE_EFFECTS: IdempotencyLevel.NO_SIDE_EFFECTS,
    descriptor_pb2.MethodOptions.IDEMPOTENT: IdempotencyLevel.IDEMPOTENT,
}
_WORD_START = re.compile(r"(?<=[a-z0-9])(?=[A-Z])|(?<=[A-Z])(?=[A-Z][a-z])")


@dataclass(frozen=True, slots=True)
class Service:
    """A generated service descriptor and the object implementing it."""

    descriptor: ServiceDescriptor
    impl: object


@dataclass(frozen=True, slots=True)
class Rpc:
    """One RPC of a registered service, resolved against its implementation."""

    info: MethodInfo[Any, Any]
    handler: Callable[..., Any]
    native_grpc: Callable[..., Any] | None
    # The generated descriptor: REST routes are read from its google.api.http option.
    descriptor: MethodDescriptor | None = None

    @property
    def path(self) -> str:
        return f"/{self.info.service_name}/{self.info.name}"

    @property
    def server_streaming(self) -> bool:
        return self.info.stream_type is StreamType.SERVER_STREAM

    @property
    def bidi_streaming(self) -> bool:
        return self.info.stream_type is StreamType.BIDI_STREAM


def resolve(services: Sequence[Service]) -> list[Rpc]:
    """Pair every RPC of every service with its handler; fail on anything unimplemented."""
    return [_resolve(service, method) for service in services for method in service.descriptor.methods]


def _resolve(service: Service, method: MethodDescriptor) -> Rpc:
    if method.client_streaming:
        # The interceptors authenticate and validate unary requests and server streams only.
        # Refusing here keeps an RPC kind they do not cover from being served unprotected.
        raise NotImplementedError(f"{method.full_name}: client-streaming RPCs are not supported")
    attribute = _WORD_START.sub("_", method.name).lower()
    handler = getattr(service.impl, attribute, None)
    if handler is None:
        raise NotImplementedError(f"{type(service.impl).__name__}.{attribute} is missing ({method.full_name})")
    return Rpc(
        info=MethodInfo(
            name=method.name,
            service_name=service.descriptor.full_name,
            input=GetMessageClass(method.input_type),
            output=GetMessageClass(method.output_type),
            idempotency_level=_IDEMPOTENCY.get(method.GetOptions().idempotency_level, IdempotencyLevel.UNKNOWN),
            stream_type=StreamType.SERVER_STREAM if method.server_streaming else StreamType.UNARY,
        ),
        handler=handler,
        native_grpc=getattr(service.impl, method.name, None),
        descriptor=method,
    )


def error_detail(message: Message) -> ErrorDetailAny:
    """A google.protobuf message as a detail of a ``ConnectError``."""
    return ErrorDetailAny(
        type_url=f"type.googleapis.com/{message.DESCRIPTOR.full_name}", value=message.SerializeToString()
    )


def rpc_error(code: Code, message: str, *, reason: str, domain: str) -> ConnectError:
    """An error carrying a ``google.rpc.ErrorInfo`` detail, so clients branch on ``reason``."""
    return ConnectError(
        code, message, details=[error_detail(error_details_pb2.ErrorInfo(reason=reason, domain=domain))]
    )


@asynccontextmanager
async def closing[T](stream: AsyncIterator[T]) -> AsyncIterator[AsyncIterator[T]]:
    """Close a handler's response stream on the way out, whatever ended the iteration.

    Without it a cancelled call leaves the handler's ``finally`` blocks (its unsubscribe) to
    the garbage collector.
    """
    try:
        yield stream
    finally:
        aclose = getattr(stream, "aclose", None)
        if aclose is not None:
            await aclose()


# ── Connect ───────────────────────────────────────────────────────────────────


def connect_endpoints(rpcs: Sequence[Rpc]) -> dict[str, Any]:
    endpoints: dict[str, Any] = {}
    for rpc in rpcs:
        if rpc.bidi_streaming:
            endpoints[rpc.path] = Endpoint.bidi_stream(method=rpc.info, function=rpc.handler)
        elif rpc.server_streaming:
            endpoints[rpc.path] = Endpoint.server_stream(method=rpc.info, function=rpc.handler)
        else:
            endpoints[rpc.path] = Endpoint.unary(method=rpc.info, function=rpc.handler)
    return endpoints


# ── Native gRPC ───────────────────────────────────────────────────────────────


def grpc_handlers(rpcs: Sequence[Rpc]) -> list[grpc.GenericRpcHandler]:
    methods: dict[str, dict[str, grpc.RpcMethodHandler]] = {}
    for rpc in rpcs:
        if rpc.bidi_streaming:
            handler = grpc.stream_stream_rpc_method_handler(
                rpc.native_grpc or _grpc_stream(rpc),
                request_deserializer=rpc.info.input.FromString,
                response_serializer=rpc.info.output.SerializeToString,
            )
        elif rpc.server_streaming:
            handler = grpc.unary_stream_rpc_method_handler(
                rpc.native_grpc or _grpc_stream(rpc),
                request_deserializer=rpc.info.input.FromString,
                response_serializer=rpc.info.output.SerializeToString,
            )
        else:
            handler = grpc.unary_unary_rpc_method_handler(
                rpc.native_grpc or _grpc_unary(rpc),
                request_deserializer=rpc.info.input.FromString,
                response_serializer=rpc.info.output.SerializeToString,
            )
        methods.setdefault(rpc.info.service_name, {})[rpc.info.name] = handler
    return [grpc.method_handlers_generic_handler(name, handlers) for name, handlers in methods.items()]


def _grpc_unary(rpc: Rpc) -> Callable[[Any, GrpcContext], Awaitable[Any]]:
    async def call(request: Any, context: GrpcContext) -> Any:
        try:
            return await rpc.handler(request, _request_context(rpc, context))
        except ConnectError as error:
            await abort_grpc(context, error)

    return call


def _grpc_stream(rpc: Rpc) -> Callable[[Any, GrpcContext], AsyncIterator[Any]]:
    async def call(request: Any, context: GrpcContext) -> AsyncIterator[Any]:
        try:
            async with closing(rpc.handler(request, _request_context(rpc, context))) as messages:
                async for message in messages:
                    yield message
        except ConnectError as error:
            await abort_grpc(context, error)

    return call


def _request_context(rpc: Rpc, context: GrpcContext) -> Context:
    # The content-type lets transport-sensitive handlers (cookies) tell native gRPC apart.
    headers = Headers({"content-type": "application/grpc"})
    for key, value in context.invocation_metadata() or ():
        if isinstance(value, str):
            headers.add(key, value)
    remaining = context.time_remaining()
    return RequestContext(
        method=rpc.info,
        http_method="POST",
        request_headers=headers,
        timeout_ms=None if remaining is None else int(remaining * 1000),
        client_address=context.peer(),
    )


def grpc_status(error: ConnectError) -> status_pb2.Status:
    """The ``google.rpc.Status`` of an error: what ``grpc-status-details-bin`` carries."""
    return status_pb2.Status(
        code=GRPC_STATUS[error.code].value[0],
        message=error.message,
        details=[
            any_pb2.Any(type_url=f"type.googleapis.com/{detail.type_name}", value=detail.message_bytes)
            for detail in error.details
        ],
    )


async def abort_grpc(context: GrpcContext, error: ConnectError) -> NoReturn:
    """End a native gRPC call with the error's code, message and details."""
    code = GRPC_STATUS[error.code]
    if error.details:
        # The standard rich-error encoding: google.rpc.Status in a binary trailer.
        context.set_trailing_metadata((("grpc-status-details-bin", grpc_status(error).SerializeToString()),))
    await context.abort(code, error.message)
    raise AssertionError("unreachable: abort always raises")
