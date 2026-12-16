"""Process initialization, concurrent servers, shutdown, and entry point.

Starting (contracts/README.md, contracts/shutdown.md section 3): an invalid configuration
value, a configured dependency that cannot be used (auth, db, redis) and a listener that
cannot be bound all end the process with a non-zero status before it serves a request.

Stopping (contracts/shutdown.md):

    signal        unready: /readyz 503, grpc.health NOT_SERVING; everything is still served
    + PRE_STOP    drain: listeners stop accepting, every open server stream ends with
                  UNAVAILABLE "server is draining", unary calls in flight complete
    then          dependencies are closed; exit status 0
"""

from __future__ import annotations

import asyncio
import contextlib
import os
import signal
import sys
from collections.abc import Sequence
from dataclasses import dataclass

import grpc.aio

from app.server.admission import Admission
from app.server.connect_server import build_asgi_app, serve_connect
from app.server.cookies import CookieAuthMiddleware, CookieManager
from app.server.grpc_server import build_grpc_server, serve_grpc
from app.server.health import Health
from app.server.reflection import reflection_rpcs
from app.server.rpc import Rpc, resolve
from app.server.types import ASGIApp
from app.services import Services, build_services
from app.services.playground_service import PlaygroundService, build_playground
from infra.config import Settings, load_config
from infra.drain import Drain
from infra.logging import configure_logging, get_logger
from infra.metrics import start_metrics_server
from infra.oidc import OIDCProvider
from infra.ratelimit import RedisStore
from infra.shutdown import ShutdownTimings
from infra.tracing import init_tracing

log = get_logger(__name__)


async def initialize_oidc_provider(auth_dsn: str) -> OIDCProvider | None:
    """Initialize configured auth, failing closed after releasing its HTTP client."""
    if not auth_dsn:
        return None

    provider = OIDCProvider.from_dsn(auth_dsn)
    try:
        await provider.initialize()
    except Exception as initialize_error:
        try:
            await provider.close()
        except Exception as close_error:
            raise initialize_error from close_error
        raise

    log.info("oidc.initialized", issuer=provider.issuer)
    return provider


_READINESS_PROBE_SECONDS = 5.0


@dataclass(frozen=True, slots=True)
class Runtime:
    """Everything that serves requests, built from the configuration and its dependencies."""

    services: Services
    rpcs: list[Rpc]
    health: Health
    drain: Drain
    admission: Admission
    asgi_app: ASGIApp
    cookie_middleware: CookieAuthMiddleware | None

    def new_grpc_server(self) -> grpc.aio.Server:
        """The native gRPC server (needs a running event loop, so it is built on demand)."""
        return build_grpc_server(self.rpcs, self.admission.provider, self.health, self.admission)


def build_runtime(
    config: Settings,
    provider: OIDCProvider | None,
    cookies: CookieManager | None,
    redis: RedisStore | None = None,
    *,
    playground: PlaygroundService | None = None,
) -> Runtime:
    """Assemble both servers. The tests build the same object, so they cover what ships."""
    drain = Drain()
    admission = Admission(
        provider, config.apis.rate_limiter(redis), config.apis.parsed_timeouts(), drain, config.apis.trusted_proxies()
    )
    # Raises ConfigError for a delegation that is only half configured.
    playground = playground or build_playground(config.playground, provider.issuer if provider else "")
    services = build_services(provider, cookies, playground)
    # Raises when a registered service does not implement one of its RPCs.
    rpcs = resolve(services.registrations())
    service_names = sorted({rpc.info.service_name for rpc in rpcs})
    health = Health(service_names)
    if config.apis.reflection:
        rpcs += reflection_rpcs(service_names)
    asgi_app, cookie_middleware = build_asgi_app(rpcs, provider, cookies, health, config.apis.cors, admission)
    return Runtime(services, rpcs, health, drain, admission, asgi_app, cookie_middleware)


async def serve(argv: Sequence[str] | None = None) -> None:
    # Raises for an invalid apis.rateLimit, apis.timeouts or playground value.
    config = load_config(argv)
    configure_logging(config.log.level, config.log_format)
    timings = ShutdownTimings.from_env()
    log.info(
        "server.starting",
        http_addr=config.apis.httpAddr,
        grpc_addr=config.apis.grpcAddr,
        metrics_addr=config.apis.metricsAddr,
    )

    if config.apis.metricsAddr:
        start_metrics_server(config.apis.metricsAddr)
    if config.apis.tracing:
        init_tracing()
    cookies = CookieManager.from_env()

    # Dependencies. Each configured one must be usable: no fallback to guest mode, to
    # memory or to "no limit". What was opened is closed again when a later one fails.
    provider: OIDCProvider | None = None
    redis: RedisStore | None = None
    async with contextlib.AsyncExitStack() as cleanup:
        provider = await initialize_oidc_provider(config.dependencies.auth)
        if provider is not None:
            cleanup.push_async_callback(provider.close)
        if config.dependencies.redis:
            redis = await RedisStore.connect(config.dependencies.redis)
            cleanup.push_async_callback(redis.close)
            log.info("ratelimit.redis_connected")
        runtime = build_runtime(config, provider, cookies, redis)
        # Closes what the conversations still have open in agentbox (bounded) and the HTTP clients.
        cleanup.push_async_callback(runtime.services.close)
        if runtime.cookie_middleware is not None:
            cleanup.push_async_callback(runtime.cookie_middleware.close)
        services, health, drain = runtime.services, runtime.health, runtime.drain

        # Two steps: `unready` takes the pod out of rotation while it keeps serving; `stop`
        # closes the listeners and drains what is in flight.
        unready = asyncio.Event()
        stop = asyncio.Event()

        def on_signal() -> None:
            if unready.is_set():
                # A second signal kills the process at once.
                log.warning("server.killed_by_second_signal")
                os._exit(1)
            unready.set()

        loop = asyncio.get_running_loop()
        for process_signal in (signal.SIGTERM, signal.SIGINT):
            loop.add_signal_handler(process_signal, on_signal)

        async def shut_down() -> None:
            await unready.wait()
            # The safety net: whatever is left when the bound is reached is cut.
            loop.call_later(timings.graceful, os._exit, 1)
            await health.set_draining()
            log.info("server.draining", pre_stop_seconds=timings.pre_stop, drain_seconds=timings.drain)
            if timings.pre_stop > 0:
                await asyncio.sleep(timings.pre_stop)
            # Phase 2: every open stream ends with UNAVAILABLE, calls that still arrive
            # are refused, the listeners stop accepting.
            drain.start()
            services.begin_draining()
            stop.set()

        async with asyncio.TaskGroup() as tasks:
            tasks.create_task(
                serve_grpc(config.apis.grpcAddr, runtime.new_grpc_server(), health, stop, timings.drain),
                name="grpc-server",
            )
            tasks.create_task(
                serve_connect(config.apis.httpAddr, runtime.asgi_app, stop, timings.drain), name="connect-server"
            )
            tasks.create_task(shut_down(), name="shutdown")
        await services.finish_background_work()
    log.info("server.stopped")


def run() -> None:
    argv = sys.argv[1:]
    try:
        import uvloop
    except ImportError:
        asyncio.run(serve(argv))
    else:
        uvloop.run(serve(argv))
