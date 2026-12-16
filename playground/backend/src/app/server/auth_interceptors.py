"""The per-call pipeline on both transports.

    HTTP port:  Gate (before the body is read): rate limit (ip rules) -> authentication ->
                rate limit (subject rules); then AuthInterceptor: metrics -> validation ->
                deadline (unary) -> handler
    gRPC port:  rate limit (ip rules) -> authentication -> validation -> rate limit
                (subject rules) -> deadline (unary) -> handler

The decisions themselves live in ``app.server.admission`` and are shared by both ports.
Every RPC kind that can be registered passes through here, streams included: a server
stream is ended with UNAVAILABLE when the server drains (contracts/shutdown.md), a unary
call gets its server-side deadline (contracts/rate-limiting.md, section 7). Native gRPC
additionally gets its span and access-log line here, because it has no ASGI middleware
around it.
"""

from __future__ import annotations

import asyncio
import uuid
import weakref
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from typing import Any

import grpc
import grpc.aio
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.request import RequestContext
from google.protobuf.message import Message
from opentelemetry import trace as otel_trace
from opentelemetry.propagate import extract as otel_extract
from opentelemetry.trace import SpanKind

from app.server.admission import (
    PUBLIC_METHODS,
    Admission,
    LimitedError,
    reset_admission_state,
    take_admitted_handoff,
)
from app.server.identity import reset_request_state, set_subject
from app.server.rpc import abort_grpc, closing
from app.server.validation import validate_request
from infra.drain import DRAINING_MESSAGE, Drain
from infra.logging import clear_context, get_logger, inject
from infra.metrics import BIDI_STREAM, SERVER_STREAM, UNARY, record_handled, record_started
from infra.oidc import OIDCProvider
from infra.ratelimit import parse_grpc_peer

log = get_logger(__name__)

# Probes are public by nature and too frequent to log, count or trace.
_GRPC_HEALTH_PREFIX = "/grpc.health.v1.Health/"

CONNECT_CODE_LABEL: dict[Code, str] = {
    Code.CANCELED: "Canceled",
    Code.UNKNOWN: "Unknown",
    Code.INVALID_ARGUMENT: "InvalidArgument",
    Code.DEADLINE_EXCEEDED: "DeadlineExceeded",
    Code.NOT_FOUND: "NotFound",
    Code.ALREADY_EXISTS: "AlreadyExists",
    Code.PERMISSION_DENIED: "PermissionDenied",
    Code.RESOURCE_EXHAUSTED: "ResourceExhausted",
    Code.FAILED_PRECONDITION: "FailedPrecondition",
    Code.ABORTED: "Aborted",
    Code.OUT_OF_RANGE: "OutOfRange",
    Code.UNIMPLEMENTED: "Unimplemented",
    Code.INTERNAL: "Internal",
    Code.UNAVAILABLE: "Unavailable",
    Code.DATA_LOSS: "DataLoss",
    Code.UNAUTHENTICATED: "Unauthenticated",
}
CONNECT_HTTP_STATUS: dict[Code, int] = {
    Code.CANCELED: 499,
    Code.UNKNOWN: 500,
    Code.INVALID_ARGUMENT: 400,
    Code.DEADLINE_EXCEEDED: 504,
    Code.NOT_FOUND: 404,
    Code.ALREADY_EXISTS: 409,
    Code.PERMISSION_DENIED: 403,
    Code.RESOURCE_EXHAUSTED: 429,
    Code.FAILED_PRECONDITION: 400,
    Code.ABORTED: 409,
    Code.OUT_OF_RANGE: 400,
    Code.UNIMPLEMENTED: 501,
    Code.INTERNAL: 500,
    Code.UNAVAILABLE: 503,
    Code.DATA_LOSS: 500,
    Code.UNAUTHENTICATED: 401,
}
_GRPC_CODE_LABEL: dict[grpc.StatusCode, str] = {
    grpc.StatusCode["CANCELLED" if code is Code.CANCELED else code.name]: label
    for code, label in CONNECT_CODE_LABEL.items()
}
_LABEL_HTTP_STATUS: dict[str, int] = {CONNECT_CODE_LABEL[code]: status for code, status in CONNECT_HTTP_STATUS.items()}


__all__ = ["PUBLIC_METHODS", "AuthInterceptor", "Gate", "authenticate", "make_grpc_auth_interceptor"]


def connect_http_status(code: Code) -> int:
    return CONNECT_HTTP_STATUS.get(code, 500)


async def authenticate(provider: OIDCProvider | None, path: str, authorization: str) -> str | None:
    """Return the subject a call runs as, or None for a public RPC; raise ConnectError."""
    return await Admission(provider).authenticate(path, authorization)


def _full_method(ctx: RequestContext[Any, Any]) -> str:
    return f"/{ctx.method.service_name}/{ctx.method.name}"


def _peer_host(client_address: str | None) -> str:
    """The host of connectrpc's ``host:port`` client address."""
    return (client_address or "").rpartition(":")[0]


def _internal(error: Exception) -> ConnectError:
    """A fault on our side (the store, a bug): the cause goes on the log line, not to the client."""
    inject(error=str(error) or type(error).__name__)
    internal = ConnectError(Code.INTERNAL, "internal error")
    internal.__cause__ = error
    return internal


async def _until_drained[T](messages: AsyncIterator[T], drain: Drain) -> AsyncIterator[T]:
    """Relay a server stream and end it with UNAVAILABLE the moment the server drains.

    One rule for every server stream, on every protocol (contracts/shutdown.md): a handler
    does not have to watch for the drain itself.
    """
    if drain.started:
        raise ConnectError(Code.UNAVAILABLE, DRAINING_MESSAGE)
    drained = asyncio.ensure_future(drain.wait())
    following: asyncio.Future[T] | None = None
    try:
        while True:
            following = asyncio.ensure_future(anext(messages))
            await asyncio.wait({following, drained}, return_when=asyncio.FIRST_COMPLETED)
            if not following.done():
                raise ConnectError(Code.UNAVAILABLE, DRAINING_MESSAGE)
            try:
                message = following.result()
            except StopAsyncIteration:
                return
            following = None
            yield message
    finally:
        drained.cancel()
        if following is not None and not following.done():
            # The handler is parked in its generator: cancel it there so its cleanup runs.
            following.cancel()
            await asyncio.wait({following})


# The calls a Gate admitted, by their request context: how AuthInterceptor knows that
# admission ran for exactly this call.
_ADMITTED: weakref.WeakSet[RequestContext[Any, Any]] = weakref.WeakSet()


class Gate:
    """Admission on the HTTP port, run before the request body is read or decoded.

    A connectrpc metadata interceptor at the front of the interceptor list: a call that is
    over its limit or not authenticated is answered in its own protocol (Connect, gRPC,
    gRPC-Web; REST through the router) without its body being looked at.
    """

    def __init__(self, admission: Admission) -> None:
        self._admission = admission

    async def on_start(self, ctx: RequestContext[Any, Any]) -> None:
        if take_admitted_handoff():
            # A REST call: the router admitted it before it built this Connect call.
            _ADMITTED.add(ctx)
            return
        headers = ctx.request_headers
        try:
            await self._admission.admit(
                _full_method(ctx),
                headers.get("authorization") or "",
                _peer_host(ctx.client_address),
                headers.getall("x-forwarded-for"),
            )
        except ConnectError as exc:
            if isinstance(exc, LimitedError):
                ctx.response_headers["retry-after"] = str(exc.retry_after_seconds)
            # Rejected calls never reach AuthInterceptor; count them here.
            service_name: str = ctx.method.service_name
            started = record_started(service_name, ctx.method.name, UNARY)
            record_handled(service_name, ctx.method.name, CONNECT_CODE_LABEL.get(exc.code, "Unknown"), started, UNARY)
            raise
        _ADMITTED.add(ctx)

    async def on_end(self, token: None, ctx: RequestContext[Any, Any], error: Exception | None, /) -> None:
        return None


class AuthInterceptor:
    """Connect interceptor: metrics, validation, the deadline of unary calls, the drain of streams.

    Admission (rate limits and authentication) normally ran in ``Gate`` before this; when
    this interceptor is installed alone it runs it itself, so no assembly can serve an RPC
    unauthenticated. connectrpc silently skips an interceptor for RPC kinds it has no
    method for, which would serve that kind unprotected; ``rpc.resolve`` therefore refuses
    to register client streams, the one kind this class does not implement.
    """

    def __init__(self, provider: OIDCProvider | None, admission: Admission | None = None) -> None:
        self._admission = admission or Admission(provider)

    async def intercept_unary[Req, Res](
        self,
        call_next: Callable[[Req, RequestContext[Any, Any]], Awaitable[Res]],
        request: Req,
        ctx: RequestContext[Any, Any],
    ) -> Res:
        async with self._observed(request, ctx, UNARY):
            seconds = self._admission.timeouts.timeout_for(_full_method(ctx))
            if seconds is None:
                return await call_next(request, ctx)
            try:
                async with asyncio.timeout(seconds) as deadline:
                    return await call_next(request, ctx)
            except TimeoutError as exc:
                if not deadline.expired():
                    raise
                raise ConnectError(Code.DEADLINE_EXCEEDED, "deadline exceeded") from exc

    async def intercept_server_stream[Req, Res](
        self,
        call_next: Callable[[Req, RequestContext[Any, Any]], AsyncIterator[Res]],
        request: Req,
        ctx: RequestContext[Any, Any],
    ) -> AsyncIterator[Res]:
        async with self._observed(request, ctx, SERVER_STREAM), closing(call_next(request, ctx)) as messages:
            async for message in _until_drained(messages, self._admission.drain):
                yield message

    async def intercept_bidi_stream[Req, Res](
        self,
        call_next: Callable[[AsyncIterator[Req], RequestContext[Any, Any]], AsyncIterator[Res]],
        request: AsyncIterator[Req],
        ctx: RequestContext[Any, Any],
    ) -> AsyncIterator[Res]:
        # Only the platform's own reflection service is bidirectional. Its request
        # messages carry nothing to validate.
        async with self._observed(None, ctx, BIDI_STREAM), closing(call_next(request, ctx)) as messages:
            async for message in _until_drained(messages, self._admission.drain):
                yield message

    @asynccontextmanager
    async def _observed(self, request: object, ctx: RequestContext[Any, Any], rpc_type: str) -> AsyncIterator[None]:
        service_name: str = ctx.method.service_name
        method_name: str = ctx.method.name
        start = record_started(service_name, method_name, rpc_type)
        label = "OK"
        try:
            if ctx not in _ADMITTED:
                headers = ctx.request_headers
                await self._admission.admit(
                    _full_method(ctx),
                    headers.get("authorization") or "",
                    _peer_host(ctx.client_address),
                    headers.getall("x-forwarded-for"),
                )
            if isinstance(request, Message):
                validate_request(request)
            try:
                yield
            except ConnectError:
                raise
            except Exception as exc:
                raise _internal(exc) from exc
        except ConnectError as exc:
            if isinstance(exc, LimitedError):
                ctx.response_headers["retry-after"] = str(exc.retry_after_seconds)
            label = CONNECT_CODE_LABEL.get(exc.code, "Unknown")
            raise
        except Exception:
            label = "Internal"
            raise
        except BaseException:
            # Client went away or the server is stopping while a stream was open.
            label = "Canceled"
            raise
        finally:
            record_handled(service_name, method_name, label, start, rpc_type)


def make_grpc_auth_interceptor(
    provider: OIDCProvider | None, admission: Admission | None = None
) -> grpc.aio.ServerInterceptor:
    """Build the native gRPC interceptor. Bearer only; cookies never enter this path."""
    tracer = otel_trace.get_tracer("agentbox-playground-backend")
    gate = admission or Admission(provider)

    def observed(full_method: str, rpc_type: str) -> Callable[[Any, grpc.aio.ServicerContext[Any, Any]], Any]:
        service_name, _, method_name = full_method.lstrip("/").rpartition("/")

        @asynccontextmanager
        async def run(request: Any, context: grpc.aio.ServicerContext[Any, Any]) -> AsyncIterator[None]:
            clear_context()
            reset_request_state()
            reset_admission_state()
            pairs = [(key, value) for key, value in context.invocation_metadata() or () if isinstance(value, str)]
            metadata = dict(pairs)
            forwarded_for = [value for key, value in pairs if key == "x-forwarded-for"]
            peer = parse_grpc_peer(context.peer() or "")
            start = record_started(service_name, method_name, rpc_type)
            fields: dict[str, Any] = {
                "action": full_method,
                "protocol": "grpc",
                "request_id": metadata.get("x-request-id") or str(uuid.uuid4()),
                "ip": gate.client_ip(peer, forwarded_for),
            }
            span = tracer.start_span(full_method, context=otel_extract(metadata), kind=SpanKind.SERVER)
            span.set_attribute("rpc.system", "grpc")
            span.set_attribute("rpc.service", service_name)
            span.set_attribute("rpc.method", method_name)
            span_context = span.get_span_context()
            if span_context.trace_id:
                inject(
                    trace_id=format(span_context.trace_id, "032x"),
                    span_id=format(span_context.span_id, "016x"),
                )

            label = "OK"
            try:
                with otel_trace.use_span(span, end_on_exit=True, record_exception=True, set_status_on_exception=True):
                    try:
                        set_subject(await _grpc_admit(gate, full_method, metadata, peer, forwarded_for, request))
                        yield
                    except ConnectError as exc:
                        if isinstance(exc, LimitedError):
                            await context.send_initial_metadata((("retry-after", str(exc.retry_after_seconds)),))
                        await abort_grpc(context, exc)
                    except grpc.aio.AbortError:
                        raise
                    except Exception as exc:
                        await abort_grpc(context, _internal(exc))
            except grpc.aio.AbortError:
                label = _GRPC_CODE_LABEL.get(context.code(), "Unknown")
                raise
            except Exception:
                label = "Internal"
                raise
            except BaseException:
                label = "Canceled"
                raise
            finally:
                record_handled(service_name, method_name, label, start, rpc_type)
                # The one access-log line of a native gRPC call, same fields as the HTTP one.
                # `status` is the HTTP equivalent of the gRPC code so one query covers both.
                status = _LABEL_HTTP_STATUS.get(label, 200)
                emit = log.error if status >= 500 else log.warning if status >= 400 else log.info
                emit("POST", **fields, status=status, grpc_code=label)

        return run

    def unary(full_method: str, behaviour: Callable[..., Awaitable[Any]]) -> Callable[..., Awaitable[Any]]:
        run = observed(full_method, UNARY)
        seconds = gate.timeouts.timeout_for(full_method)

        async def call(request: Any, context: grpc.aio.ServicerContext[Any, Any]) -> Any:
            async with run(request, context):
                if seconds is None:
                    return await behaviour(request, context)
                try:
                    async with asyncio.timeout(seconds) as deadline:
                        return await behaviour(request, context)
                except TimeoutError as exc:
                    if not deadline.expired():
                        raise
                    raise ConnectError(Code.DEADLINE_EXCEEDED, "deadline exceeded") from exc

        return call

    def stream(full_method: str, behaviour: Callable[..., Any], rpc_type: str) -> Callable[..., AsyncIterator[Any]]:
        run = observed(full_method, rpc_type)

        async def call(request: Any, context: grpc.aio.ServicerContext[Any, Any]) -> AsyncIterator[Any]:
            async with run(request, context):
                result = behaviour(request, context)
                if hasattr(result, "__aiter__"):
                    async with closing(result) as messages:
                        async for message in _until_drained(messages, gate.drain):
                            yield message
                else:
                    # Handlers written against context.write() return a plain coroutine.
                    await result

        return call

    class GRPCAuthInterceptor(grpc.aio.ServerInterceptor):  # type: ignore[misc]
        async def intercept_service(
            self,
            continuation: Callable[[grpc.HandlerCallDetails], Awaitable[grpc.RpcMethodHandler]],
            handler_call_details: grpc.HandlerCallDetails,
        ) -> grpc.RpcMethodHandler | None:
            handler = await continuation(handler_call_details)
            full_method: str = handler_call_details.method
            if handler is None or full_method.startswith(_GRPC_HEALTH_PREFIX):
                return handler

            # Every handler kind is wrapped; an unwrapped one would bypass authentication.
            codecs = {
                "request_deserializer": handler.request_deserializer,
                "response_serializer": handler.response_serializer,
            }
            if handler.unary_unary is not None:
                return grpc.unary_unary_rpc_method_handler(unary(full_method, handler.unary_unary), **codecs)
            if handler.unary_stream is not None:
                return grpc.unary_stream_rpc_method_handler(
                    stream(full_method, handler.unary_stream, SERVER_STREAM), **codecs
                )
            if handler.stream_unary is not None:
                return grpc.stream_unary_rpc_method_handler(unary(full_method, handler.stream_unary), **codecs)
            return grpc.stream_stream_rpc_method_handler(
                stream(full_method, handler.stream_stream, BIDI_STREAM), **codecs
            )

    return GRPCAuthInterceptor()


async def _grpc_admit(
    gate: Admission, full_method: str, metadata: dict[str, str], peer: str, forwarded_for: list[str], request: object
) -> str | None:
    """The gRPC-port sequence: ip rules, authentication, validation, subject rules."""
    outcome = await gate.pre_auth(full_method, peer, forwarded_for)
    if outcome.rejection is not None:
        raise outcome.rejection
    gate.refuse_when_draining()
    subject = await gate.authenticate(full_method, metadata.get("authorization", ""))
    # A client stream arrives as an iterator; there is no message yet.
    if isinstance(request, Message):
        validate_request(request)
    await gate.limit_subject(full_method, subject, outcome.client_ip)
    return subject
