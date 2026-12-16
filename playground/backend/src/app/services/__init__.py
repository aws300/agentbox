"""The services this backend serves. Registering a new one is the two marked lines below."""

from __future__ import annotations

from dataclasses import dataclass

from app.server.cookies import CookieManager
from app.server.rpc import Service
from app.services.auth_service import AuthService
from app.services.playground_service import PlaygroundService
from auth.v1 import auth_pb2
from infra.oidc import OIDCProvider
from playground.v1 import playground_pb2


@dataclass(frozen=True, slots=True)
class Services:
    auth: AuthService
    playground: PlaygroundService

    def registrations(self) -> list[Service]:
        """Descriptor + implementation pairs; every transport is built from this list."""
        return [
            Service(auth_pb2.DESCRIPTOR.services_by_name["AuthService"], self.auth),
            Service(playground_pb2.DESCRIPTOR.services_by_name["PlaygroundService"], self.playground),  # (2)
        ]

    def begin_draining(self) -> None:
        """The server began to drain. Open chat streams are ended by the interceptors; the
        playground starts closing what its conversations have open in agentbox."""
        self.playground.begin_draining()

    async def finish_background_work(self) -> None:
        """After the listeners are closed. The playground's last work is in `close`."""

    async def close(self) -> None:
        await self.playground.close()
        await self.auth.close()


def build_services(
    provider: OIDCProvider | None, cookies: CookieManager | None, playground: PlaygroundService
) -> Services:
    return Services(
        auth=AuthService(provider=provider, cookies=cookies),
        playground=playground,  # (1) construct it (app/services/playground_service.py: build_playground)
    )
