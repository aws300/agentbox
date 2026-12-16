"""Process readiness, shared by HTTP ``/readyz`` and ``grpc.health.v1`` on the gRPC port."""

from __future__ import annotations

from collections.abc import Iterable

from grpc_health.v1 import health_pb2
from grpc_health.v1.health import aio as grpc_health_aio


class Health:
    """NOT_SERVING until the servers are up and again from the moment shutdown starts.

    Liveness (``/healthz``) is deliberately not derived from this: a draining or
    not-yet-ready process must be taken out of rotation, not restarted.
    """

    def __init__(self, service_names: Iterable[str]) -> None:
        # "" is the conventional name for "the whole server".
        self._names = ("", *service_names)
        self._started = False
        self._dependencies_ok = True
        self.servicer = grpc_health_aio.HealthServicer()

    @property
    def serving(self) -> bool:
        return self._started and self._dependencies_ok

    async def _publish(self) -> None:
        status = health_pb2.HealthCheckResponse.SERVING if self.serving else health_pb2.HealthCheckResponse.NOT_SERVING
        for name in self._names:
            await self.servicer.set(name, status)

    async def set_serving(self) -> None:
        self._started = True
        await self._publish()

    async def set_dependencies_ok(self, ok: bool) -> None:
        """Readiness follows the dependencies: not ready while the database does not answer."""
        if ok != self._dependencies_ok:
            self._dependencies_ok = ok
            await self._publish()

    async def set_draining(self) -> None:
        self._started = False
        # Marks every service NOT_SERVING and makes later set() calls no-ops.
        await self.servicer.enter_graceful_shutdown()
