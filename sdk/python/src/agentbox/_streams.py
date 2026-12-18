"""The two bidirectional calls of a box: the interactive shell and a command with standard input.

They run as Connect over WebSocket: one WebSocket per call on the procedure's path, with the
subprotocol ``connectrpc.1+json`` and text messages that start with one letter. ``M`` carries the
request headers (the access token goes there, never on the handshake or in the URL), ``B`` one
JSON message, ``C`` the end of the client's messages and ``S`` the end of the call, with its error.

The WebSocket itself comes from the ``websockets`` package: install ``agentbox[streams]``.
"""

from __future__ import annotations

import base64
import json
from collections.abc import AsyncIterator, Iterator, Mapping
from datetime import timedelta
from typing import Any

from ._errors import AgentboxError, FailedPreconditionError, StreamIncompleteError, error_from_end_stream
from ._errors import error_from_response as _error_from_response
from ._types import ExecEvent, ExecResult, format_duration

__all__ = ["AsyncCommandStream", "AsyncShell", "CommandStream", "Shell", "is_stdin_not_supported"]

SUBPROTOCOL = "connectrpc.1+json"
MAX_MESSAGE = 16 << 20
OPEN_TIMEOUT = 10.0
# How many bytes of input one message carries. The server takes 1 MiB.
CHUNK = 256 << 10
SIGNALS = {"term": "EXEC_SIGNAL_TERM", "kill": "EXEC_SIGNAL_KILL"}


def is_stdin_not_supported(err: BaseException) -> bool:
    """Whether err is the refusal of execute_command_stream by an environment that cannot feed a
    running command. Use execute_command there."""
    return isinstance(err, FailedPreconditionError) and err.message.startswith("stdin_not_supported")


def _websockets() -> Any:
    try:
        import websockets
        import websockets.asyncio.client
        import websockets.sync.client
    except ImportError as exc:  # pragma: no cover - depends on the installation
        raise ImportError(
            "the shell and stdin streams need the websockets package: pip install 'agentbox[streams]'"
        ) from exc
    return websockets


def ws_url(base_url: str, method: str) -> str:
    scheme, rest = base_url.split("://", 1)
    return ("wss://" if scheme == "https" else "ws://") + rest + "/agentbox.v1.BoxService/" + method


def _options(user_agent: str, extra: Mapping[str, Any] | None) -> dict[str, Any]:
    options: dict[str, Any] = {"open_timeout": OPEN_TIMEOUT, "max_size": MAX_MESSAGE}
    options.update(extra or {})
    # Fixed by the protocol; the handshake never carries the token.
    options.update(subprotocols=[SUBPROTOCOL], user_agent_header=user_agent)
    return options


def _headers_message(auth: str) -> str:
    return "M" + json.dumps([["authorization", auth]], separators=(",", ":"))


def _message(msg: Mapping[str, Any]) -> str:
    return "B" + json.dumps(msg, separators=(",", ":"))


def _handshake_error(exc: BaseException) -> AgentboxError:
    """The error of a refused or failed handshake. The address is left out of it."""
    response = getattr(exc, "response", None)
    if response is not None:
        return _error_from_response(
            response.status_code, {k.lower(): v for k, v in response.headers.raw_items()}, response.body or b""
        )
    return AgentboxError(f"the WebSocket could not be opened ({type(exc).__name__})")


def _decode(frame: Any) -> dict[str, Any] | None:
    """One message of the server: a dict for a message, None for response headers. The end of
    the call raises StopIteration, or the error the server ended it with."""
    if not isinstance(frame, str) or not frame:
        raise AgentboxError("the server sent an unknown Connect message")
    kind, body = frame[0], frame[1:]
    if kind == "M":
        return None
    if kind == "B":
        msg = json.loads(body) if body else {}
        return msg if isinstance(msg, dict) else {}
    if kind == "S":
        end = json.loads(body) if body else {}
        if isinstance(end, dict) and isinstance(end.get("error"), dict):
            raise error_from_end_stream(end["error"], end.get("metadata"))
        raise StopIteration
    raise AgentboxError("the server sent an unknown Connect message")


def _incomplete(exc: BaseException) -> StreamIncompleteError:
    return StreamIncompleteError(f"the stream broke ({type(exc).__name__}); the result is unknown")


def shell_start(box_id: str, cols: int | None, rows: int | None) -> dict[str, Any]:
    start: dict[str, Any] = {"boxId": box_id}
    if cols or rows:
        start["size"] = {"cols": cols or 0, "rows": rows or 0}
    return {"start": start}


def command_start(box_id: str, command: str, timeout: timedelta | float | None) -> dict[str, Any]:
    start: dict[str, Any] = {"boxId": box_id, "command": command}
    if timeout is not None:
        start["timeout"] = format_duration(timeout)
    return {"start": start}


def _bytes(data: bytes | str) -> bytes:
    return data.encode() if isinstance(data, str) else bytes(data)


def _chunks(key: str, data: bytes | str) -> Iterator[str]:
    raw = _bytes(data)
    for i in range(0, len(raw), CHUNK):
        yield _message({key: base64.b64encode(raw[i : i + CHUNK]).decode()})


def _signal(signal: str) -> str:
    try:
        return _message({"signal": SIGNALS[signal.lower()]})
    except KeyError:
        raise ValueError(f"signal must be one of {sorted(SIGNALS)}") from None


def _collect(events: list[ExecEvent]) -> ExecResult:
    out = "".join(e.stdout for e in events if e.stdout is not None)
    err = "".join(e.stderr for e in events if e.stderr is not None)
    exits = [e.exit for e in events if e.exit is not None]
    if not exits:
        raise StreamIncompleteError("the execution ended without an exit event; its result is unknown")
    return ExecResult(out, err, exits[-1].exit_code, exits[-1].error, exits[-1].duration)


# --- Sync -------------------------------------------------------------------------------------


class _Call:
    """One call over its own WebSocket."""

    def __init__(self, url: str, auth: str, first: Mapping[str, Any], user_agent: str, extra: Mapping[str, Any] | None):
        ws = _websockets()
        self._closed_error = ws.exceptions.ConnectionClosed
        try:
            # Entered as a context manager: what connect() returns directly differs by version.
            self._ws = ws.sync.client.connect(url, **_options(user_agent, extra)).__enter__()
        except (OSError, ws.exceptions.WebSocketException, TimeoutError) as exc:
            raise _handshake_error(exc) from None
        self._done = False
        try:
            self._ws.send(_headers_message(auth))
            self._ws.send(_message(first))
        except BaseException:
            self._ws.close()
            raise

    def send(self, text: str) -> None:
        try:
            self._ws.send(text)
        except self._closed_error as exc:
            raise _incomplete(exc) from exc

    def next(self) -> dict[str, Any] | None:
        """The next message, or None at the clean end of the call."""
        while not self._done:
            try:
                msg = _decode(self._ws.recv())
            except StopIteration:
                self.close()
                return None
            except self._closed_error as exc:
                self._done = True
                raise _incomplete(exc) from exc
            except BaseException:
                self.close()
                raise
            if msg is not None:
                return msg
        return None

    def close(self, half_close: bool = False) -> None:
        if half_close and not self._done:
            try:
                self._ws.send("C")
            except Exception:  # noqa: BLE001 - the connection is going away anyway
                pass
        self._done = True
        self._ws.close()


class Shell:
    """The interactive shell of a box: a login shell on a terminal.

    Iterate it (or call ``read()``) for what the terminal prints, as bytes; ``write()`` types into
    it. One thread may read while another writes. The output ends when the shell exited
    (``exited`` is then True). agentbox ends a session whose output is not read (an
    ``AgentboxError`` with code ``aborted``, its message starts with ``slow_reader``) and one that
    is an hour old (code ``deadline_exceeded``, ``max_stream_age``). ``close()`` ends the shell. Output is untrusted content.
    """

    def __init__(self, call: _Call) -> None:
        self._call = call
        self.exited = False

    def read(self) -> bytes | None:
        """The next piece of output, or None when the shell ended."""
        while True:
            msg = self._call.next()
            if msg is None:
                return None
            if "exit" in msg:
                self.exited = True
            if msg.get("data"):
                return base64.b64decode(msg["data"])

    def __iter__(self) -> Iterator[bytes]:
        while (data := self.read()) is not None:
            yield data

    def write(self, data: bytes | str) -> None:
        """Type into the terminal."""
        for text in _chunks("data", data):
            self._call.send(text)

    def resize(self, cols: int, rows: int) -> None:
        self._call.send(_message({"resize": {"cols": cols, "rows": rows}}))

    def close(self) -> None:
        self._call.close(half_close=True)

    def __enter__(self) -> Shell:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


class CommandStream:
    """A running command that takes standard input. Iterate it for its events, or call
    ``collect()``; ``write()`` feeds its input. A command that reads its input to the end only
    exits after ``close_stdin()``. Never retried."""

    def __init__(self, call: _Call) -> None:
        self._call = call

    def __iter__(self) -> Iterator[ExecEvent]:
        while (msg := self._call.next()) is not None:
            yield ExecEvent.from_json(msg)

    def collect(self) -> ExecResult:
        """Read the whole execution: stdout, stderr, exit code."""
        return _collect(list(self))

    def write(self, data: bytes | str) -> None:
        for text in _chunks("stdin", data):
            self._call.send(text)

    def close_stdin(self) -> None:
        """End the command's standard input. The events keep coming until the command exits."""
        self._call.send(_message({"closeStdin": True}))

    def signal(self, signal: str) -> None:
        """Send "term" or "kill" to the command."""
        self._call.send(_signal(signal))

    def close(self) -> None:
        self._call.close()

    def __enter__(self) -> CommandStream:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


def open_call(base_url: str, method: str, auth: str, first: Mapping[str, Any], user_agent: str, extra: Any) -> _Call:
    return _Call(ws_url(base_url, method), auth, first, user_agent, extra)


# --- Async ------------------------------------------------------------------------------------


class _AsyncCall:
    def __init__(self, ws: Any, closed_error: type[BaseException]) -> None:
        self._ws = ws
        self._closed_error = closed_error
        self._done = False

    @classmethod
    async def open(
        cls, url: str, auth: str, first: Mapping[str, Any], user_agent: str, extra: Mapping[str, Any] | None
    ) -> _AsyncCall:
        ws = _websockets()
        try:
            conn = await ws.asyncio.client.connect(url, **_options(user_agent, extra))
        except (OSError, ws.exceptions.WebSocketException, TimeoutError) as exc:
            raise _handshake_error(exc) from None
        call = cls(conn, ws.exceptions.ConnectionClosed)
        try:
            await conn.send(_headers_message(auth))
            await conn.send(_message(first))
        except BaseException:
            await conn.close()
            raise
        return call

    async def send(self, text: str) -> None:
        try:
            await self._ws.send(text)
        except self._closed_error as exc:
            raise _incomplete(exc) from exc

    async def next(self) -> dict[str, Any] | None:
        while not self._done:
            try:
                msg = _decode(await self._ws.recv())
            except StopIteration:
                await self.close()
                return None
            except self._closed_error as exc:
                self._done = True
                raise _incomplete(exc) from exc
            except BaseException:
                await self.close()
                raise
            if msg is not None:
                return msg
        return None

    async def close(self, half_close: bool = False) -> None:
        if half_close and not self._done:
            try:
                await self._ws.send("C")
            except Exception:  # noqa: BLE001 - the connection is going away anyway
                pass
        self._done = True
        await self._ws.close()


class AsyncShell:
    """The interactive shell of a box (async). See ``Shell``."""

    def __init__(self, call: _AsyncCall) -> None:
        self._call = call
        self.exited = False

    async def read(self) -> bytes | None:
        while True:
            msg = await self._call.next()
            if msg is None:
                return None
            if "exit" in msg:
                self.exited = True
            if msg.get("data"):
                return base64.b64decode(msg["data"])

    async def __aiter__(self) -> AsyncIterator[bytes]:
        while (data := await self.read()) is not None:
            yield data

    async def write(self, data: bytes | str) -> None:
        for text in _chunks("data", data):
            await self._call.send(text)

    async def resize(self, cols: int, rows: int) -> None:
        await self._call.send(_message({"resize": {"cols": cols, "rows": rows}}))

    async def aclose(self) -> None:
        await self._call.close(half_close=True)

    async def __aenter__(self) -> AsyncShell:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()


class AsyncCommandStream:
    """A running command that takes standard input (async). See ``CommandStream``."""

    def __init__(self, call: _AsyncCall) -> None:
        self._call = call

    async def __aiter__(self) -> AsyncIterator[ExecEvent]:
        while (msg := await self._call.next()) is not None:
            yield ExecEvent.from_json(msg)

    async def collect(self) -> ExecResult:
        return _collect([e async for e in self])

    async def write(self, data: bytes | str) -> None:
        for text in _chunks("stdin", data):
            await self._call.send(text)

    async def close_stdin(self) -> None:
        await self._call.send(_message({"closeStdin": True}))

    async def signal(self, signal: str) -> None:
        await self._call.send(_signal(signal))

    async def aclose(self) -> None:
        await self._call.close()

    async def __aenter__(self) -> AsyncCommandStream:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()


async def open_async_call(
    base_url: str, method: str, auth: str, first: Mapping[str, Any], user_agent: str, extra: Any
) -> _AsyncCall:
    return await _AsyncCall.open(ws_url(base_url, method), auth, first, user_agent, extra)
