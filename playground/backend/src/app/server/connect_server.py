"""Hypercorn/Connect HTTP server and middleware assembly."""

from __future__ import annotations

import asyncio
import functools
from collections.abc import Sequence
from typing import Any

from hypercorn.asyncio import serve as hypercorn_serve
from hypercorn.config import Config as HypercornConfig
from hypercorn.protocol.h2 import H2Protocol

from app.server.admission import Admission
from app.server.auth_interceptors import AuthInterceptor, Gate
from app.server.connect_app import build_connect_app
from app.server.cookies import CookieAuthMiddleware, CookieManager
from app.server.health import Health
from app.server.middleware import (
    AccessLogMiddleware,
    CORSMiddleware,
    HealthCheckMiddleware,
    PreAuthMiddleware,
    TracingMiddleware,
)
from app.server.rest import RestRouter
from app.server.rpc import Rpc
from app.server.types import ASGIApp
from infra.config import CorsConfig, bind_address
from infra.logging import get_logger
from infra.oidc import OIDCProvider

log = get_logger(__name__)


def build_asgi_app(
    rpcs: Sequence[Rpc],
    provider: OIDCProvider | None,
    cookies: CookieManager | None,
    health: Health,
    cors: CorsConfig | None = None,
    admission: Admission | None = None,
) -> tuple[ASGIApp, CookieAuthMiddleware | None]:
    """The complete HTTP stack. Tests drive this same object, so they cover what ships.

    Order, outermost to innermost:
    Health -> AccessLog -> Tracing -> CORS -> rate limit (ip rules) -> Cookie rewrite ->
    Router (Connect RPC, REST route, or 404) -> Connect [Gate: authentication, rate limit
    (subject rules); AuthInterceptor: metrics, validation, deadline, drain] -> handler.
    """
    admission = admission or Admission(provider)
    connect_app = build_connect_app(rpcs, (Gate(admission), AuthInterceptor(provider, admission)))
    router = RestRouter(connect_app, rpcs, admission)
    inner: ASGIApp = router
    cookie_middleware: CookieAuthMiddleware | None = None
    if cookies is not None and provider is not None:
        cookie_middleware = CookieAuthMiddleware(inner, cookies, provider)
        inner = cookie_middleware
    inner = TracingMiddleware(CORSMiddleware(PreAuthMiddleware(inner, router, router, admission), cors))
    return HealthCheckMiddleware(AccessLogMiddleware(inner, admission), health), cookie_middleware


class _EndedStream:
    """Stands in for an HTTP/2 stream whose response is complete: late request data is dropped."""

    idle = True

    async def handle(self, event: object) -> None:
        return None


class _Streams(dict[int, Any]):
    def __missing__(self, stream_id: int) -> _EndedStream:
        return _ENDED_STREAM


_ENDED_STREAM = _EndedStream()
_h2_guard_installed = False


def tolerate_request_data_after_the_response() -> None:
    """Work around a Hypercorn defect that a rejected call would otherwise trigger.

    Admission answers before the request body is read (a rejected token, a rate limit). On
    HTTP/2 the client's DATA frames for that stream can arrive after the response has
    ended. For a response without trailers (REST, Connect unary) Hypercorn 0.18.0 then
    looks the stream up in a dict it has already removed it from, and the KeyError ends
    the handler of the whole connection, taking every other call multiplexed on it down
    too. (It guards END_STREAM against this, but not DATA.) The fix is to hand it a dict
    that answers a missing stream with one that ignores what it is given; flow control is
    still acknowledged by h2 itself.

    tests/test_platform.py reproduces it on a raw HTTP/2 connection and fails without this
    guard; drop the guard when Hypercorn handles the case.
    """
    global _h2_guard_installed
    if _h2_guard_installed:
        return
    _h2_guard_installed = True
    original = H2Protocol.__init__

    @functools.wraps(original)
    def guarded(self: H2Protocol, *args: Any, **kwargs: Any) -> None:
        original(self, *args, **kwargs)
        self.streams = _Streams(self.streams)

    H2Protocol.__init__ = guarded  # type: ignore[method-assign]


async def serve_connect(addr: str, app: ASGIApp, stop_event: asyncio.Event, drain_seconds: float) -> None:
    tolerate_request_data_after_the_response()
    hypercorn_config = HypercornConfig()
    hypercorn_config.bind = [bind_address(addr)]
    hypercorn_config.h2_max_concurrent_streams = 250
    # How long in-flight requests get once the listener has stopped accepting.
    hypercorn_config.graceful_timeout = drain_seconds
    log.info("connect.starting", addr=hypercorn_config.bind[0])

    await hypercorn_serve(
        app,  # type: ignore[arg-type]
        hypercorn_config,
        shutdown_trigger=stop_event.wait,
    )
    log.info("connect.stopped")
