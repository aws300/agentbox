"""HTTP middleware for probes, access logging, tracing, and CORS."""

from __future__ import annotations

import uuid
from typing import Any, cast
from urllib.parse import urlsplit

from opentelemetry import trace as otel_trace
from opentelemetry.propagate import extract as otel_extract
from opentelemetry.trace import SpanKind, Status, StatusCode

from app.server.admission import Admission, remember_pre_auth, reset_admission_state
from app.server.health import Health
from app.server.identity import reset_request_state
from app.server.rest import ROUTE_KEY, Resolved, RestRouter, peer_host
from app.server.types import ASGIApp, ASGIReceive, ASGISend
from infra.config import CorsConfig
from infra.logging import clear_context, get_logger, inject

log = get_logger(__name__)

LIVENESS_PATH = "/healthz"
READINESS_PATH = "/readyz"
_PROBE_PATHS = frozenset({LIVENESS_PATH, READINESS_PATH})


def _protocol(content_type: str) -> str:
    """Which of the protocols served on the HTTP port a request speaks."""
    if content_type.startswith("application/grpc-web"):
        return "grpc-web"
    if content_type.startswith("application/grpc"):
        return "grpc"
    return "connect"


class PreAuthMiddleware:
    """The rate limit of the ``ip`` rules, before a request's credentials are looked at.

    It runs in front of the cookie rewrite and only decides; the answer is written further
    in, by the layer that speaks the request's protocol (the Connect application for an
    RPC, the REST router otherwise), which is why a limited request goes straight to
    ``limited``: the router without the cookie middleware in between.
    """

    def __init__(self, app: ASGIApp, limited: ASGIApp, router: RestRouter, admission: Admission) -> None:
        self._app = app
        self._limited = limited
        self._router = router
        self._admission = admission

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        # CORS preflights are never limited.
        if scope["type"] != "http" or scope.get("method") == "OPTIONS":
            await self._app(scope, receive, send)
            return
        resolved = self._router.resolve(scope)
        forwarded_for = [
            value.decode("latin-1") for key, value in scope.get("headers", []) if key == b"x-forwarded-for"
        ]
        outcome = await self._admission.pre_auth(resolved.method, peer_host(scope), forwarded_for)
        remember_pre_auth(outcome)
        if outcome.rejection is not None:
            await self._limited(scope, receive, send)
        else:
            await self._app(scope, receive, send)


class AccessLogMiddleware:
    """One log line per request; handlers add fields to it with ``infra.logging.inject``.

    The caller's identity is one of those fields: the auth interceptor injects ``user_id``
    after validating the token, so the token is not validated a second time here.
    """

    def __init__(self, app: ASGIApp, admission: Admission | None = None) -> None:
        self._app = app
        # Without one nobody is trusted: the logged ip is the peer.
        self._admission = admission or Admission()

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        if scope["type"] != "http" or scope.get("path") in _PROBE_PATHS:
            await self._app(scope, receive, send)
            return

        clear_context()
        reset_request_state()
        reset_admission_state()
        raw_headers = cast(list[tuple[bytes, bytes]], scope.get("headers", []))
        headers = {key.decode().lower(): value.decode() for key, value in raw_headers}
        fields: dict[str, Any] = {
            "request_id": headers.get("x-request-id") or str(uuid.uuid4()),
            # The one client IP (contracts/rate-limiting.md section 4): the peer, or what a
            # trusted proxy appended to X-Forwarded-For. Never the leftmost entry, never
            # X-Real-IP or another header the caller can send.
            "ip": self._admission.client_ip(
                peer_host(scope), [value.decode("latin-1") for key, value in raw_headers if key == b"x-forwarded-for"]
            ),
        }

        status = {"code": 200, "sent": False}

        async def capture_send(message: dict[str, Any]) -> None:
            if message["type"] == "http.response.start":
                status["code"] = message["status"]
                status["sent"] = True
            await send(message)

        try:
            await self._app(scope, receive, capture_send)
        except Exception:
            if not status["sent"]:
                status["code"] = 500
            raise
        finally:
            code = status["code"]
            # The router resolved the request further in. `action` is the RPC's full
            # method, also for a REST call: one name per RPC, whatever the protocol.
            resolved: Resolved | None = scope.get(ROUTE_KEY)
            protocol = _protocol(headers.get("content-type", ""))
            if resolved is not None and not resolved.rpc and protocol == "connect":
                protocol = "rest"
            entry = {
                "action": resolved.method if resolved is not None else scope.get("path", ""),
                "protocol": protocol,
                **fields,
                "status": code,
            }
            method: str = scope.get("method", "POST")
            if code >= 500:
                log.error(method, **entry)
            elif code >= 400:
                log.warning(method, **entry)
            else:
                log.info(method, **entry)


class TracingMiddleware:
    def __init__(self, app: ASGIApp) -> None:
        self._app = app
        self._tracer = otel_trace.get_tracer("agentbox-playground-backend")

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        if scope["type"] != "http" or scope.get("path") in _PROBE_PATHS:
            await self._app(scope, receive, send)
            return

        raw_headers = cast(list[tuple[bytes, bytes]], scope.get("headers", []))
        headers = {key.decode().lower(): value.decode() for key, value in raw_headers}
        method: str = scope.get("method", "")
        path: str = scope.get("path", "")
        with self._tracer.start_as_current_span(
            f"{method} {path}",
            context=otel_extract(headers),
            kind=SpanKind.SERVER,
        ) as span:
            span.set_attribute("http.request.method", method)
            span.set_attribute("url.path", path)
            rpc_parts = path.strip("/").split("/")
            if len(rpc_parts) == 2:
                span.set_attribute("rpc.system", _protocol(headers.get("content-type", "")))
                span.set_attribute("rpc.service", rpc_parts[0])
                span.set_attribute("rpc.method", rpc_parts[1])
            span_context = span.get_span_context()
            if span_context.trace_id:
                inject(trace_id=format(span_context.trace_id, "032x"), span_id=format(span_context.span_id, "016x"))

            async def trace_send(message: dict[str, Any]) -> None:
                if message["type"] == "http.response.start":
                    response_status = message["status"]
                    span.set_attribute("http.response.status_code", response_status)
                    if response_status >= 500:
                        span.set_status(Status(StatusCode.ERROR))
                await send(message)

            try:
                await self._app(scope, receive, trace_send)
            except Exception as exc:
                span.record_exception(exc)
                span.set_status(Status(StatusCode.ERROR, str(exc)))
                raise


class HealthCheckMiddleware:
    """``/healthz`` is liveness (always 200); ``/readyz`` is readiness (503 while not serving)."""

    def __init__(self, app: ASGIApp, health: Health) -> None:
        self._app = app
        self._health = health

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        if scope["type"] != "http" or scope.get("path") not in _PROBE_PATHS:
            await self._app(scope, receive, send)
            return
        ready = scope["path"] == LIVENESS_PATH or self._health.serving
        # Same bodies as the Go backend.
        body = b"SERVING" if ready else b"NOT_SERVING"
        await send(
            {
                "type": "http.response.start",
                "status": 200 if ready else 503,
                "headers": [(b"content-type", b"text/plain"), (b"content-length", str(len(body)).encode())],
            }
        )
        await send({"type": "http.response.body", "body": body})


class CORSMiddleware:
    """CORS with the semantics of common-go's ``newCORSHandler``, driven by ``apis.cors``.

    A cross-origin request gets the headers when its Origin is allowed: any origin when the
    allow-list is empty or contains "*" (the shared default), otherwise only listed ones.
    Credentials are allowed because cookie sessions need them, so the origin is echoed and
    never answered with a literal "*".
    """

    _ALLOW_HEADERS = (
        "Authorization, Content-Type, Accept, X-Project-Id, X-Device-Id, X-Request-Id, X-Request-Timestamp, "
        "Connect-Protocol-Version, Connect-Timeout-Ms, Grpc-Timeout, X-Grpc-Web, X-User-Agent"
    )
    _EXPOSE_HEADERS = "Connect-Content-Encoding, Grpc-Status, Grpc-Message, Grpc-Status-Details-Bin"

    def __init__(self, app: ASGIApp, config: CorsConfig | None = None) -> None:
        config = config or CorsConfig()
        self._app = app
        self._disabled = config.disabled
        self._allow_all = not config.allowed_origins or "*" in config.allowed_origins
        self._allowed = frozenset(origin.lower() for origin in config.allowed_origins)
        self._allow_headers = ", ".join([self._ALLOW_HEADERS, *config.allowed_headers]).encode()
        self._expose_headers = ", ".join([self._EXPOSE_HEADERS, *config.expose_headers]).encode()

    def _headers_for(self, origin: str, host: str) -> list[tuple[bytes, bytes]]:
        if not origin or urlsplit(origin).netloc == host:
            return []
        if not (self._allow_all or origin.lower() in self._allowed):
            return []
        return [
            (b"access-control-allow-origin", origin.encode()),
            (b"access-control-allow-credentials", b"true"),
            (b"access-control-allow-methods", b"POST, GET, PUT, DELETE, PATCH, OPTIONS"),
            (b"access-control-allow-headers", self._allow_headers),
            (b"access-control-expose-headers", self._expose_headers),
            (b"access-control-max-age", b"86400"),
            (b"vary", b"Origin, Accept-Encoding"),
        ]

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        if scope["type"] != "http" or self._disabled:
            await self._app(scope, receive, send)
            return

        raw_headers = cast(list[tuple[bytes, bytes]], scope.get("headers", []))
        headers = {key.lower(): value for key, value in raw_headers}
        cors_headers = self._headers_for(headers.get(b"origin", b"").decode(), headers.get(b"host", b"").decode())
        if scope["method"] == "OPTIONS":
            await send(
                {"type": "http.response.start", "status": 200, "headers": [*cors_headers, (b"content-length", b"0")]}
            )
            await send({"type": "http.response.body", "body": b""})
            return

        async def cors_send(message: dict[str, Any]) -> None:
            if message["type"] == "http.response.start" and cors_headers:
                message = {**message, "headers": [*message.get("headers", []), *cors_headers]}
            await send(message)

        await self._app(scope, receive, cors_send)
