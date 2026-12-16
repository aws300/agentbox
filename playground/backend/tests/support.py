"""Shared test helpers: a real server stack, signed tokens and an in-process ASGI client."""

from __future__ import annotations

import asyncio
import base64
import functools
import json
import time
from dataclasses import dataclass, field
from typing import Any

from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from google.rpc import error_details_pb2

from app.server.admission import Admission
from app.server.health import Health
from app.server.lifecycle import Runtime, build_runtime
from app.server.rpc import Rpc
from app.server.types import ASGIApp
from app.services import Services
from app.services.playground_service import PlaygroundService
from infra.config import CorsConfig, Settings
from infra.oidc import Discovery, OIDCProvider

ISSUER = "https://issuer.example.com"
CLIENT_ID = "test-client"
KID = "test-key"


@functools.cache
def _signing_key() -> rsa.RSAPrivateKey:
    return rsa.generate_private_key(public_exponent=65537, key_size=2048)


def _b64(value: object) -> str:
    return base64.urlsafe_b64encode(json.dumps(value).encode()).rstrip(b"=").decode()


def token_for(subject: str, *, exp_offset: int = 3600) -> str:
    """A JWT the test provider accepts, issued to ``subject``."""
    claims = {"iss": ISSUER, "aud": CLIENT_ID, "sub": subject, "exp": int(time.time()) + exp_offset}
    signing_input = f"{_b64({'alg': 'RS256', 'kid': KID})}.{_b64(claims)}"
    signature = _signing_key().sign(signing_input.encode(), padding.PKCS1v15(), hashes.SHA256())
    return f"{signing_input}.{base64.urlsafe_b64encode(signature).rstrip(b'=').decode()}"


def test_provider() -> OIDCProvider:
    provider = OIDCProvider(CLIENT_ID, "", ISSUER, "openid")
    provider._discovery = Discovery(issuer=ISSUER)
    provider._keys = {KID: _signing_key().public_key()}
    return provider


test_provider.__test__ = False  # type: ignore[attr-defined]  # a helper, not a test


@dataclass
class Stack:
    """Everything `lifecycle.serve` builds, minus the sockets."""

    provider: OIDCProvider | None
    runtime: Runtime

    @property
    def services(self) -> Services:
        return self.runtime.services

    @property
    def rpcs(self) -> list[Rpc]:
        return self.runtime.rpcs

    @property
    def health(self) -> Health:
        return self.runtime.health

    @property
    def app(self) -> ASGIApp:
        return self.runtime.asgi_app

    @property
    def admission(self) -> Admission:
        return self.runtime.admission

    async def close(self) -> None:
        await self.services.close()
        if self.provider is not None:
            await self.provider.close()


def settings_for(config: dict[str, Any] | None = None, cors: CorsConfig | None = None) -> Settings:
    """Settings from the dotted keys the contract cases use ('apis.rateLimit', 'apis.timeouts')."""
    data: dict[str, Any] = {}
    for key, value in (config or {}).items():
        section, _, name = key.partition(".")
        data.setdefault(section, {})[name] = value
    settings = Settings(**data)
    if cors is not None:
        settings.apis.cors = cors
    return settings


def make_stack(
    *,
    auth: bool = True,
    cors: CorsConfig | None = None,
    config: dict[str, Any] | None = None,
    playground: PlaygroundService | None = None,
) -> Stack:
    provider = test_provider() if auth else None
    runtime = build_runtime(settings_for(config, cors), provider, None, playground=playground)
    return Stack(provider, runtime)


def error_info(details: list[dict[str, Any]]) -> error_details_pb2.ErrorInfo | None:
    """The google.rpc.ErrorInfo among the details of a Connect JSON error, if any."""
    for detail in details:
        if detail.get("type") == "google.rpc.ErrorInfo":
            value = detail["value"]
            return error_details_pb2.ErrorInfo.FromString(base64.b64decode(value + "=" * (-len(value) % 4)))
    return None


# ── In-process ASGI client ────────────────────────────────────────────────────


def _scope(method: str, path: str, headers: dict[str, str]) -> dict[str, Any]:
    return {
        "type": "http",
        "asgi": {"version": "3.0"},
        "http_version": "2",
        "method": method,
        "scheme": "http",
        "path": path,
        "raw_path": path.encode(),
        "root_path": "",
        "query_string": b"",
        "headers": [(key.lower().encode(), value.encode()) for key, value in headers.items()],
        "client": ("127.0.0.1", 50000),
        "server": ("api.example.com", 80),
        "extensions": {},
    }


@dataclass
class Response:
    status: int
    headers: dict[str, str]
    body: bytes

    def json(self) -> dict[str, Any]:
        parsed: dict[str, Any] = json.loads(self.body or b"{}")
        return parsed


async def request(
    app: ASGIApp,
    path: str,
    body: bytes = b"",
    *,
    method: str = "POST",
    headers: dict[str, str] | None = None,
) -> Response:
    """One buffered HTTP exchange with the ASGI app."""
    sent = False
    never = asyncio.Event()

    async def receive() -> dict[str, Any]:
        nonlocal sent
        if not sent:
            sent = True
            return {"type": "http.request", "body": body, "more_body": False}
        await never.wait()
        raise AssertionError("unreachable")

    response = Response(0, {}, b"")

    async def send(message: dict[str, Any]) -> None:
        if message["type"] == "http.response.start":
            response.status = message["status"]
            response.headers = {key.decode().lower(): value.decode() for key, value in message.get("headers", [])}
        elif message["type"] == "http.response.body":
            response.body += message.get("body", b"")

    await asyncio.wait_for(app(_scope(method, path, headers or {}), receive, send), 5)
    return response


async def call(app: ASGIApp, rpc: str, message: dict[str, Any], *, token: str | None = None) -> Response:
    """A Connect unary call with a JSON body."""
    headers = {"content-type": "application/json", "connect-protocol-version": "1", "host": "api.example.com"}
    if token:
        headers["authorization"] = f"Bearer {token}"
    return await request(app, rpc, json.dumps(message).encode(), headers=headers)


@dataclass
class ConnectStream:
    """A Connect server-streaming call (``application/connect+json``) read message by message."""

    status: int = 0
    messages: list[dict[str, Any]] = field(default_factory=list)
    # The end-of-stream envelope: {} on success, {"error": {...}} otherwise.
    end: dict[str, Any] | None = None
    _changed: asyncio.Condition = field(default_factory=asyncio.Condition)
    _disconnect: asyncio.Event = field(default_factory=asyncio.Event)
    _reading: asyncio.Event = field(default_factory=asyncio.Event)
    _task: asyncio.Task[None] | None = None
    _buffer: bytes = b""
    _consumed: int = 0

    @classmethod
    async def open(
        cls,
        app: ASGIApp,
        rpc: str,
        message: dict[str, Any],
        *,
        token: str | None = None,
        headers: dict[str, str] | None = None,
    ) -> ConnectStream:
        stream = cls()
        stream._reading.set()
        payload = json.dumps(message).encode()
        body = b"\x00" + len(payload).to_bytes(4, "big") + payload
        headers = {
            "content-type": "application/connect+json",
            "connect-protocol-version": "1",
            "host": "api.example.com",
            **(headers or {}),
        }
        if token:
            headers["authorization"] = f"Bearer {token}"
        sent = False

        async def receive() -> dict[str, Any]:
            nonlocal sent
            if not sent:
                sent = True
                return {"type": "http.request", "body": body, "more_body": False}
            await stream._disconnect.wait()
            return {"type": "http.disconnect"}

        async def send(event: dict[str, Any]) -> None:
            # A client that is not reading exerts backpressure: the server's send() waits.
            await stream._reading.wait()
            async with stream._changed:
                if event["type"] == "http.response.start":
                    stream.status = event["status"]
                elif event["type"] == "http.response.body":
                    stream._feed(event.get("body", b""))
                stream._changed.notify_all()

        stream._task = asyncio.create_task(app(_scope("POST", rpc, headers), receive, send))
        return stream

    def _feed(self, chunk: bytes) -> None:
        self._buffer += chunk
        while len(self._buffer) >= 5:
            size = int.from_bytes(self._buffer[1:5], "big")
            if len(self._buffer) < 5 + size:
                return
            flags, payload = self._buffer[0], json.loads(self._buffer[5 : 5 + size] or b"{}")
            self._buffer = self._buffer[5 + size :]
            if flags & 0x02:
                self.end = payload
            else:
                self.messages.append(payload)

    async def wait_for_messages(self, count: int, timeout: float = 3.0) -> None:
        """Block until ``count`` messages have arrived in total, or the stream has ended."""
        async with self._changed:
            await asyncio.wait_for(
                self._changed.wait_for(lambda: len(self.messages) >= count or self.end is not None), timeout
            )

    async def take(self, count: int, timeout: float = 3.0) -> list[dict[str, Any]]:
        """The next ``count`` unread messages, in order."""
        await self.wait_for_messages(self._consumed + count, timeout)
        taken = self.messages[self._consumed : self._consumed + count]
        assert len(taken) == count, f"stream ended early: {self.end}"
        self._consumed += count
        return taken

    def stop_reading(self) -> None:
        self._reading.clear()

    def resume_reading(self) -> None:
        self._reading.set()

    @property
    def unread(self) -> list[dict[str, Any]]:
        return self.messages[self._consumed :]

    async def wait_closed(self, timeout: float = 3.0) -> None:
        assert self._task is not None
        await asyncio.wait_for(asyncio.shield(self._task), timeout)

    async def cancel(self) -> None:
        """Disconnect like a client that went away and wait for the server side to finish."""
        self._disconnect.set()
        assert self._task is not None
        await asyncio.wait({self._task}, timeout=3.0)
        assert self._task.done(), "server did not finish the stream after the client disconnected"
