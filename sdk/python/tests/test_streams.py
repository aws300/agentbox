"""The shell and the command with standard input, against a WebSocket server that speaks Connect
over WebSocket the way agentbox does."""

from __future__ import annotations

import asyncio
import base64
import json
import os
import threading
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from typing import Any

import pytest

import agentbox

websockets = pytest.importorskip("websockets")
from websockets.sync.server import ServerConnection, serve

TOKEN = "eyJhbGciOiJSUzI1NiJ9.test-token.sig"


def b64(text: str) -> str:
    return base64.b64encode(text.encode()).decode()


@contextmanager
def fake(method: str, handler: Callable[[ServerConnection, list[Any]], None]) -> Iterator[tuple[str, list[Any]]]:
    """Serve one procedure. ``seen`` collects what the client sent after the headers."""
    seen: list[Any] = []

    def serve_one(conn: ServerConnection) -> None:
        request = conn.request
        assert request is not None
        seen.append({"path": request.path, "authorization": request.headers.get("Authorization")})
        assert conn.subprotocol == "connectrpc.1+json"
        # The token travels in the first message, never on the handshake.
        assert conn.recv() == "M" + json.dumps([["authorization", "Bearer " + TOKEN]], separators=(",", ":"))
        handler(conn, seen)

    with serve(serve_one, "127.0.0.1", 0, subprotocols=["connectrpc.1+json"]) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.socket.getsockname()[1]}", seen
        finally:
            server.shutdown()
            thread.join(5)
    assert seen[0] == {"path": f"/agentbox.v1.BoxService/{method}", "authorization": None}


def shell_server(conn: ServerConnection, seen: list[Any]) -> None:
    seen.append(conn.recv())  # start
    conn.send("M[]")
    conn.send('B{"data":"%s"}' % b64("$ "))
    seen.append(conn.recv())  # data
    seen.append(conn.recv())  # resize
    conn.send('B{"data":"%s"}' % b64("hi\r\n"))
    conn.send('B{"exit":{}}')
    conn.send("S{}")


def command_server(conn: ServerConnection, seen: list[Any]) -> None:
    seen.append(conn.recv())
    conn.send("M[]")
    while True:
        text = conn.recv()
        seen.append(text)
        msg = json.loads(text[1:])
        if msg.get("closeStdin") or msg.get("signal"):
            break
        out = base64.b64decode(msg["stdin"]).decode().upper()
        conn.send("B" + json.dumps({"event": {"stdout": out}}))
    conn.send('B{"event":{"exit":{"exitCode":3,"duration":"0.5s"}}}')
    conn.send("S{}")


SHELL_SENT = [
    'B{"start":{"boxId":"bx_1","size":{"cols":120,"rows":40}}}',
    'B{"data":"%s"}' % b64("echo hi\n"),
    'B{"resize":{"cols":80,"rows":24}}',
]


def test_shell() -> None:
    with fake("Shell", shell_server) as (base, seen):
        with agentbox.Client(base, token=lambda: TOKEN) as ab, ab.shell("bx_1", cols=120, rows=40) as sh:
            assert sh.read() == b"$ "
            sh.write("echo hi\n")
            sh.resize(80, 24)
            assert b"".join(sh) == b"hi\r\n"
            assert sh.exited and sh.read() is None
    assert seen[1:] == SHELL_SENT


def test_command_stream() -> None:
    with fake("ExecuteCommandStream", command_server) as (base, seen):
        with agentbox.Client(base, token=lambda: TOKEN) as ab:
            with ab.execute_command_stream("bx_1", "tr a-z A-Z", timeout=60) as cmd:
                cmd.write(b"one\n")
                events = iter(cmd)
                assert next(events).stdout == "ONE\n"
                cmd.close_stdin()
                assert next(events).exit.exit_code == 3
                assert list(events) == []
            with ab.execute_command_stream("bx_1", "sleep 300") as cmd:
                cmd.signal("term")
                assert cmd.collect().exit_code == 3
                with pytest.raises(ValueError):
                    cmd.signal("hup")
    assert seen[1:4] == [
        'B{"start":{"boxId":"bx_1","command":"tr a-z A-Z","timeout":"60s"}}',
        'B{"stdin":"%s"}' % b64("one\n"),
        'B{"closeStdin":true}',
    ]
    assert seen[-1] == 'B{"signal":"EXEC_SIGNAL_TERM"}'


def test_stream_errors() -> None:
    def refuse(conn: ServerConnection, seen: list[Any]) -> None:
        conn.recv()
        conn.send(
            'S{"error":{"code":"failed_precondition","message":"stdin_not_supported: environment \\"code\\" '
            'cannot feed a running command; use ExecuteCommand"}}'
        )

    with fake("ExecuteCommandStream", refuse) as (base, _):
        with agentbox.Client(base, token=lambda: TOKEN) as ab, ab.execute_command_stream("bx_1", "cat") as cmd:
            with pytest.raises(agentbox.FailedPreconditionError) as info:
                cmd.collect()
            assert agentbox.is_stdin_not_supported(info.value)
            assert not agentbox.is_stdin_not_supported(agentbox.FailedPreconditionError("no shell"))

    def slow(conn: ServerConnection, seen: list[Any]) -> None:
        conn.recv()
        conn.send('S{"error":{"code":"aborted","message":"slow_reader: the stream was ended"}}')

    with fake("Shell", slow) as (base, _), agentbox.Client(base, token=lambda: TOKEN) as ab, ab.shell("bx_1") as sh:
        with pytest.raises(agentbox.AgentboxError) as info:
            sh.read()
        assert info.value.code == "aborted" and info.value.message.startswith("slow_reader")

    # A connection that ends without the end of the call is an unknown result.
    with fake("Shell", lambda conn, seen: conn.recv() and None) as (base, _):
        with agentbox.Client(base, token=lambda: TOKEN) as ab, ab.shell("bx_1") as sh:
            with pytest.raises(agentbox.StreamIncompleteError):
                sh.read()


def test_refused_handshake() -> None:
    def refuse(conn: Any, request: Any) -> Any:
        return conn.respond(403, "origin not allowed\n")

    with serve(lambda conn: None, "127.0.0.1", 0, process_request=refuse) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        base = f"http://127.0.0.1:{server.socket.getsockname()[1]}"
        with agentbox.Client(base, token=lambda: TOKEN) as ab:
            with pytest.raises(agentbox.PermissionDeniedError) as info:
                ab.shell("bx_1")
            assert TOKEN not in str(info.value) and base not in str(info.value)
        server.shutdown()


def test_async_streams() -> None:
    async def main(base: str, shell: bool) -> None:
        async with agentbox.AsyncClient(base, token=lambda: TOKEN) as ab:
            if shell:
                async with await ab.shell("bx_1", cols=120, rows=40) as sh:
                    assert await sh.read() == b"$ "
                    await sh.write("echo hi\n")
                    await sh.resize(80, 24)
                    assert b"".join([d async for d in sh]) == b"hi\r\n"
                    assert sh.exited
            else:
                async with await ab.execute_command_stream("bx_1", "tr a-z A-Z") as cmd:
                    await cmd.write("one\n")
                    await cmd.close_stdin()
                    result = await cmd.collect()
                    assert (result.stdout, result.exit_code) == ("ONE\n", 3)

    with fake("Shell", shell_server) as (base, seen):
        asyncio.run(main(base, True))
    assert seen[1:] == SHELL_SENT
    with fake("ExecuteCommandStream", command_server) as (base, _):
        asyncio.run(main(base, False))


@pytest.mark.skipif(
    not all(os.environ.get(k) for k in ("AGENTBOX_URL", "AGENTBOX_TOKEN", "AGENTBOX_BOX_ID")),
    reason="AGENTBOX_URL, AGENTBOX_TOKEN and AGENTBOX_BOX_ID are not set",
)
def test_live_streams() -> None:
    """Against a real agentbox and a ready box with a shell and stdin. The backend's end-to-end
    test runs it against the server it starts (AGENTBOX_SDK_E2E)."""
    base, token, box_id = (os.environ[k] for k in ("AGENTBOX_URL", "AGENTBOX_TOKEN", "AGENTBOX_BOX_ID"))
    with agentbox.Client(base, token=lambda: token) as ab:
        with ab.shell(box_id, cols=132, rows=43) as sh:
            sh.write("echo sdk-$((6*7)) size=$(stty size); exit\n")
            out = b"".join(sh).decode()
            assert "sdk-42" in out and "size=43 132" in out and sh.exited
        with ab.execute_command_stream(box_id, "tr a-z A-Z; exit 5") as cmd:
            cmd.write("from the python sdk\n")
            cmd.close_stdin()
            result = cmd.collect()
            assert (result.stdout, result.exit_code) == ("FROM THE PYTHON SDK\n", 5)
        with ab.execute_command_stream(box_id, "exec sleep 300") as cmd:
            cmd.signal("term")
            assert cmd.collect().exit_code != 0
    with agentbox.Client(base, token=lambda: "not-a-token") as bad, bad.shell(box_id) as sh:
        with pytest.raises(agentbox.UnauthenticatedError):
            sh.read()

    async def main() -> None:
        async with agentbox.AsyncClient(base, token=lambda: token) as ab:
            async with await ab.execute_command_stream(box_id, "wc -c") as cmd:
                await cmd.write(b"12345")
                await cmd.close_stdin()
                assert (await cmd.collect()).stdout.strip() == "5"

    asyncio.run(main())
