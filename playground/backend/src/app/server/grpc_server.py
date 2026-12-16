"""Native gRPC server lifecycle."""

from __future__ import annotations

import asyncio
from collections.abc import Sequence

import grpc.aio
from grpc_health.v1 import health_pb2_grpc

from app.server.admission import Admission
from app.server.auth_interceptors import make_grpc_auth_interceptor
from app.server.health import Health
from app.server.rpc import Rpc, grpc_handlers
from infra.config import bind_address
from infra.logging import get_logger
from infra.oidc import OIDCProvider

log = get_logger(__name__)


def build_grpc_server(
    rpcs: Sequence[Rpc], provider: OIDCProvider | None, health: Health, admission: Admission | None = None
) -> grpc.aio.Server:
    server = grpc.aio.server(interceptors=[make_grpc_auth_interceptor(provider, admission)])
    server.add_generic_rpc_handlers(grpc_handlers(rpcs))
    health_pb2_grpc.add_HealthServicer_to_server(health.servicer, server)
    return server


async def serve_grpc(
    addr: str,
    server: grpc.aio.Server,
    health: Health,
    stop_event: asyncio.Event,
    drain_seconds: float,
) -> None:
    address = bind_address(addr)
    server.add_insecure_port(address)
    await server.start()
    await health.set_serving()
    log.info("grpc.started", addr=address)
    try:
        await stop_event.wait()
    finally:
        # Stops accepting, lets in-flight calls finish for the grace period, then cancels.
        await server.stop(grace=drain_seconds)
        log.info("grpc.stopped")
