"""The Connect ASGI application: Connect, gRPC-Web and gRPC on the HTTP port.

Interceptor order matters: connectrpc runs the metadata interceptors at the front of the
list (``Gate``) before it reads the request body.
"""

from __future__ import annotations

from collections.abc import Sequence

from connectrpc.interceptor import Interceptor
from connectrpc.server import ConnectASGIApplication

from app.server.codecs import default_codecs
from app.server.rpc import Rpc, connect_endpoints
from app.server.types import ASGIApp


class _ConnectApp(ConnectASGIApplication[None]):
    @property
    def path(self) -> str:
        return "/"


def build_connect_app(rpcs: Sequence[Rpc], interceptors: Sequence[Interceptor]) -> ASGIApp:
    endpoints = connect_endpoints(rpcs)
    app: ASGIApp = _ConnectApp(
        service=None,
        endpoints=lambda _: endpoints,
        interceptors=interceptors,
        codecs=default_codecs(),
    )
    return app
