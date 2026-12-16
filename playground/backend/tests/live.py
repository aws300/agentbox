"""A live server for the contract tests: the real assembly behind real loopback listeners.

``LiveServer`` runs exactly what ``lifecycle.serve`` runs (``build_runtime``): Hypercorn
with the complete ASGI stack on one port (HTTP/1.1 and h2c) and ``grpc.aio`` with the gRPC
interceptor on another, both on 127.0.0.1. The contract cases are sent over those sockets,
so listener, middleware, interceptors, routing, handlers and store are all the shipped ones.

The HTTP client here is deliberately a raw one: the cases say a request must be sent
exactly as written, which a client library that normalizes URLs cannot promise.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import socket
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from typing import Any

import grpc
import grpc.aio

from app.server.connect_server import serve_connect
from support import Stack, make_stack, token_for


def free_port() -> int:
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port: int = probe.getsockname()[1]
        return port


@dataclass
class HTTPResponse:
    status: int
    headers: dict[str, str]
    body: bytes

    def json(self) -> Any:
        return json.loads(self.body) if self.body else {}


class HTTPStream:
    """An HTTP/1.1 response read incrementally (a REST NDJSON stream, a Connect stream)."""

    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        self._reader = reader
        self._writer = writer
        self.status = 0
        self.headers: dict[str, str] = {}
        self._buffer = bytearray()
        self._chunked = False
        self._remaining: int | None = None
        self._eof = False

    async def read_head(self) -> None:
        status_line = await self._reader.readline()
        self.status = int(status_line.split()[1])
        while (line := await self._reader.readline()) not in (b"\r\n", b"\n", b""):
            name, _, value = line.decode("latin-1").partition(":")
            self.headers[name.strip().lower()] = value.strip()
        self._chunked = self.headers.get("transfer-encoding", "").lower() == "chunked"
        if "content-length" in self.headers:
            self._remaining = int(self.headers["content-length"])

    async def _fill(self) -> bool:
        """Read some more of the body into the buffer; False at its end."""
        if self._eof:
            return False
        if self._chunked:
            size_line = await self._reader.readline()
            size = int(size_line.split(b";")[0].strip() or b"0", 16) if size_line else 0
            if size == 0:
                self._eof = True
                return False
            self._buffer += await self._reader.readexactly(size)
            await self._reader.readline()
            return True
        if self._remaining is not None:
            if self._remaining == 0:
                self._eof = True
                return False
            chunk = await self._reader.read(self._remaining)
            self._remaining -= len(chunk)
        else:
            chunk = await self._reader.read(65536)
        if not chunk:
            self._eof = True
            return False
        self._buffer += chunk
        return True

    async def read_all(self) -> bytes:
        while await self._fill():
            pass
        return bytes(self._buffer)

    async def line(self, timeout: float = 5.0) -> bytes | None:
        """The next line of the body without its newline; None when the body has ended."""

        async def read() -> bytes | None:
            while b"\n" not in self._buffer:
                if not await self._fill():
                    if self._buffer:
                        rest = bytes(self._buffer)
                        self._buffer.clear()
                        return rest
                    return None
            index = self._buffer.index(b"\n")
            found = bytes(self._buffer[:index])
            del self._buffer[: index + 1]
            return found

        return await asyncio.wait_for(read(), timeout)

    async def envelope(self, timeout: float = 5.0) -> tuple[int, bytes] | None:
        """The next Connect envelope ``(flags, payload)``; None when the body has ended."""

        async def read() -> tuple[int, bytes] | None:
            while len(self._buffer) < 5 or len(self._buffer) < 5 + int.from_bytes(self._buffer[1:5], "big"):
                if not await self._fill():
                    return None
            size = int.from_bytes(self._buffer[1:5], "big")
            flags, payload = self._buffer[0], bytes(self._buffer[5 : 5 + size])
            del self._buffer[: 5 + size]
            return flags, payload

        return await asyncio.wait_for(read(), timeout)

    async def pending(self, wait: float = 0.15) -> bool:
        """Whether more of the body arrives within ``wait`` seconds."""
        if self._buffer:
            return True
        try:
            return await asyncio.wait_for(self._fill(), wait)
        except TimeoutError:
            return False

    async def close(self) -> None:
        self._writer.close()
        with contextlib.suppress(Exception):
            await self._writer.wait_closed()


async def open_http(
    port: int, method: str, target: str, headers: dict[str, str] | None = None, body: bytes | None = None
) -> HTTPStream:
    """One HTTP/1.1 request on its own connection; the response is returned with its head read."""
    reader, writer = await asyncio.open_connection("127.0.0.1", port)
    lines = [f"{method} {target} HTTP/1.1"]
    merged = {"host": f"127.0.0.1:{port}", "connection": "close"}
    merged.update({name.lower(): value for name, value in (headers or {}).items()})
    if body is not None:
        merged["content-length"] = str(len(body))
    lines += [f"{name}: {value}" for name, value in merged.items()]
    writer.write(("\r\n".join(lines) + "\r\n\r\n").encode("latin-1") + (body or b""))
    await writer.drain()
    stream = HTTPStream(reader, writer)
    await asyncio.wait_for(stream.read_head(), 10.0)
    return stream


@dataclass
class LiveServer:
    stack: Stack
    http_port: int
    grpc_port: int
    auth: bool
    _channels: dict[int, grpc.aio.Channel] = field(default_factory=dict)

    @classmethod
    @asynccontextmanager
    async def start(cls, *, auth: bool = False, config: dict[str, Any] | None = None) -> AsyncIterator[LiveServer]:
        stack = make_stack(auth=auth, config=config)
        http_port = free_port()
        stop = asyncio.Event()
        # The production function: Hypercorn with the same settings and the same guards.
        http_task = asyncio.create_task(serve_connect(f"127.0.0.1:{http_port}", stack.app, stop, 1.0))
        grpc_server = stack.runtime.new_grpc_server()
        grpc_port = grpc_server.add_insecure_port("127.0.0.1:0")
        await grpc_server.start()
        await stack.health.set_serving()
        server = cls(stack, http_port, grpc_port, auth)
        try:
            await server._wait_listening()
            yield server
        finally:
            for channel in server._channels.values():
                await channel.close()
            # What lifecycle.serve does at phase 2 and after.
            stack.runtime.drain.start()
            stack.services.begin_draining()
            stop.set()
            await grpc_server.stop(grace=0.5)
            with contextlib.suppress(Exception):
                await asyncio.wait_for(http_task, 5.0)
            await stack.close()

    async def _wait_listening(self) -> None:
        for _ in range(200):
            try:
                _, writer = await asyncio.open_connection("127.0.0.1", self.http_port)
            except OSError:
                await asyncio.sleep(0.01)
                continue
            writer.close()
            return
        raise AssertionError("the HTTP listener did not come up")

    def token(self, subject: str | None) -> str | None:
        """A Bearer token for ``subject`` when the server validates tokens."""
        return token_for(subject) if self.auth and subject else None

    def channel(self, port: int | None = None) -> grpc.aio.Channel:
        port = port or self.grpc_port
        if port not in self._channels:
            self._channels[port] = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
        return self._channels[port]

    async def open(
        self, method: str, target: str, headers: dict[str, str] | None = None, body: bytes | None = None
    ) -> HTTPStream:
        """Send the request line exactly as written and return the response, head read."""
        return await open_http(self.http_port, method, target, headers, body)

    async def http(
        self, method: str, target: str, headers: dict[str, str] | None = None, body: bytes | None = None
    ) -> HTTPResponse:
        stream = await self.open(method, target, headers, body)
        try:
            content = b"" if method == "HEAD" else await asyncio.wait_for(stream.read_all(), 10.0)
            if method == "HEAD":
                # A HEAD response has no body, whatever Content-Length says; anything
                # the server sent anyway would be read here.
                with contextlib.suppress(TimeoutError):
                    content = await asyncio.wait_for(stream._reader.read(), 0.2)
            return HTTPResponse(stream.status, stream.headers, content)
        finally:
            await stream.close()
