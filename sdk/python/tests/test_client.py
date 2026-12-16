from __future__ import annotations

import asyncio
import json
import struct
from collections.abc import Callable
from datetime import datetime, timedelta, timezone
from typing import Any

import httpx
import pytest

import agentbox

TOKEN = "eyJhbGciOiJSUzI1NiJ9.test-token.sig"
BASE = "https://agentbox.example.com"

BOX = {
    "boxId": "bx_1",
    "name": "demo",
    "environment": "code",
    "state": "BOX_STATE_READY",
    "createTime": "2026-12-16T10:00:00.123456789Z",
    "idleTimeout": "900s",
    "capabilities": {"executeCode": True, "files": True, "ports": [8080]},
}

Handler = Callable[[httpx.Request], httpx.Response]


def frame(msg: dict[str, Any], flags: int = 0) -> bytes:
    data = json.dumps(msg).encode()
    return struct.pack(">BI", flags, len(data)) + data


def stream_response(*frames: bytes) -> httpx.Response:
    return httpx.Response(200, headers={"content-type": "application/connect+json"}, content=b"".join(frames))


def request_message(request: httpx.Request) -> dict[str, Any]:
    body = request.content
    if request.headers["content-type"] == "application/connect+json":
        flags, size = struct.unpack(">BI", body[:5])
        assert flags == 0 and size == len(body) - 5
        return json.loads(body[5:])
    assert request.headers["content-type"] == "application/json"
    return json.loads(body)


class Fake:
    """A fake agentbox: handlers keyed by "Service/Method"."""

    def __init__(self, handlers: dict[str, Handler]) -> None:
        self.handlers = handlers
        self.calls = 0

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.calls += 1
        assert request.method == "POST"
        assert request.headers["connect-protocol-version"] == "1"
        if request.headers.get("authorization") != f"Bearer {TOKEN}":
            return httpx.Response(401, json={"code": "unauthenticated", "message": "no token"})
        key = request.url.path.removeprefix("/agentbox.v1.")
        return self.handlers[key](request)


def client(fake: Fake, **kw: Any) -> agentbox.Client:
    return agentbox.Client(
        BASE, agentbox.StaticToken(TOKEN), http_client=httpx.Client(transport=httpx.MockTransport(fake)), **kw
    )


def test_create_box() -> None:
    def create(request: httpx.Request) -> httpx.Response:
        assert request_message(request) == {"environment": "code", "name": "demo", "idleTimeout": "300s"}
        return httpx.Response(200, json={"box": BOX})

    box = client(Fake({"BoxService/CreateBox": create})).create_box("code", name="demo", idle_timeout=300)
    assert box.box_id == "bx_1" and box.state == "READY"
    assert box.idle_timeout == timedelta(minutes=15)
    assert box.create_time == datetime(2026, 12, 16, 10, 0, 0, 123456, tzinfo=timezone.utc)
    assert box.capabilities.ports == (8080,)


@pytest.mark.parametrize(
    ("status", "headers", "body", "cls", "retry_after"),
    [
        (404, {}, {"code": "not_found", "message": "box not found"}, agentbox.NotFoundError, None),
        (401, {}, {"code": 16, "message": "invalid token"}, agentbox.UnauthenticatedError, None),
        (403, {}, None, agentbox.PermissionDeniedError, None),
        (409, {}, {"code": "already_exists"}, agentbox.AlreadyExistsError, None),
        (429, {"Retry-After": "7"}, {"code": "resource_exhausted"}, agentbox.ResourceExhaustedError, 7.0),
        (503, {"Retry-After": "2"}, None, agentbox.UnavailableError, 2.0),
        (501, {}, None, agentbox.UnimplementedError, None),
        (400, {}, {"code": "failed_precondition"}, agentbox.FailedPreconditionError, None),
        (422, {}, None, agentbox.FailedPreconditionError, None),
    ],
)
def test_errors(status: int, headers: dict[str, str], body: Any, cls: type, retry_after: float | None) -> None:
    def get(_: httpx.Request) -> httpx.Response:
        if body is None:
            return httpx.Response(status, headers=headers, text="<html>proxy page</html>")
        return httpx.Response(status, headers=headers, json=body)

    with pytest.raises(cls) as info:
        client(Fake({"BoxService/GetBox": get})).get_box("bx_1")
    assert info.value.http_status == status
    assert info.value.retry_after == retry_after
    assert TOKEN not in str(info.value) and TOKEN not in repr(info.value)


def test_named_create_retried_on_unavailable() -> None:
    answers = [httpx.Response(503, headers={"Retry-After": "0"}, json={"code": "unavailable"})]

    def create(_: httpx.Request) -> httpx.Response:
        return answers.pop() if answers else httpx.Response(200, json={"box": BOX})

    fake = Fake({"BoxService/CreateBox": create})
    assert client(fake).create_box("code", name="demo").box_id == "bx_1"
    assert fake.calls == 2


def test_unnamed_create_not_retried() -> None:
    fake = Fake({"BoxService/CreateBox": lambda _: httpx.Response(503, json={"code": "unavailable"})})
    with pytest.raises(agentbox.UnavailableError):
        client(fake).create_box("code")
    assert fake.calls == 1


def test_execute_code() -> None:
    def execute(request: httpx.Request) -> httpx.Response:
        assert request_message(request) == {"boxId": "bx_1", "language": "LANGUAGE_PYTHON", "code": "print(1)"}
        return stream_response(
            frame({"event": {"stdout": "1\n"}}),
            frame({"event": {"stderr": "warn"}}),
            frame({"event": {"exit": {"exitCode": 3, "duration": "0.25s"}}}),
            frame({}, flags=2),
        )

    result = client(Fake({"BoxService/ExecuteCode": execute})).execute_code("bx_1", "print(1)").collect()
    assert result == agentbox.ExecResult("1\n", "warn", 3, "", timedelta(seconds=0.25))


def test_stream_end_error() -> None:
    def execute(request: httpx.Request) -> httpx.Response:
        assert request_message(request)["timeout"] == "60s"
        return stream_response(
            frame({"event": {"stdout": "partial"}}),
            frame(
                {"error": {"code": "resource_exhausted", "message": "quota"}, "metadata": {"Retry-After": ["4"]}},
                flags=2,
            ),
        )

    stream = client(Fake({"BoxService/ExecuteCommand": execute})).execute_command("bx_1", "ls", timeout=60)
    events: list[agentbox.ExecEvent] = []
    with pytest.raises(agentbox.ResourceExhaustedError) as info:
        events.extend(stream)
    assert events == [agentbox.ExecEvent(stdout="partial")]
    assert info.value.retry_after == 4.0


def test_broken_stream_not_retried() -> None:
    fake = Fake({"BoxService/ExecuteCode": lambda _: stream_response(frame({"event": {"stdout": "x"}}))})
    with pytest.raises(agentbox.StreamIncompleteError):
        client(fake).execute_code("bx_1", "x").collect()
    assert fake.calls == 1


def test_files() -> None:
    def write(request: httpx.Request) -> httpx.Response:
        assert request_message(request)["files"] == [
            {"path": "a.txt", "text": "hi"},
            {"path": "b.bin", "data": "AAEC"},
        ]
        return httpx.Response(200, json={})

    fake = Fake(
        {
            "BoxService/WriteFiles": write,
            "BoxService/ReadFiles": lambda _: httpx.Response(
                200, json={"files": [{"path": "a.txt", "text": "hi"}, {"path": "b.bin", "data": "AAEC"}]}
            ),
            "BoxService/ListFiles": lambda _: httpx.Response(200, json={"files": [{"path": "a.txt", "size": "2"}]}),
            "BoxService/RemoveFiles": lambda _: httpx.Response(200, json={}),
        }
    )
    ab = client(fake)
    ab.write_files("bx_1", {"a.txt": "hi", "b.bin": b"\x00\x01\x02"})
    files = ab.read_files("bx_1", ["a.txt", "b.bin"])
    assert files[0].text == "hi" and files[1].data == b"\x00\x01\x02"
    assert ab.list_files("bx_1")[0].size == 2
    ab.remove_files("bx_1", ["a.txt"])


def test_browser_connect_and_secrets_hidden() -> None:
    fake = Fake(
        {
            "BrowserService/ConnectBrowser": lambda _: httpx.Response(
                200, json={"cdpUrl": "wss://agentbox.example.com/v1/browsers/br_1/cdp"}
            ),
            "BrowserService/CreateBrowserTicket": lambda _: httpx.Response(
                200, json={"cdpUrl": "wss://agentbox.example.com/v1/browsers/br_1/cdp?ticket=SECRET"}
            ),
            "BrowserService/RequestLiveView": lambda _: httpx.Response(
                200, json={"viewPageUrl": "https://agentbox.example.com/view/r1"}
            ),
        }
    )
    ab = client(fake)
    conn = ab.connect_browser("br_1")
    assert conn.headers == {"Authorization": f"Bearer {TOKEN}"}
    ticket = ab.create_browser_ticket("br_1")
    assert "ticket=" in ticket.url
    for text in (repr(conn), str(conn), repr(ticket), repr(agentbox.StaticToken(TOKEN))):
        assert TOKEN not in text and "SECRET" not in text
    assert ab.request_live_view("br_1").view_page_url.endswith("/view/r1")


def test_invoke_agent() -> None:
    def invoke(request: httpx.Request) -> httpx.Response:
        assert request_message(request) == {"name": "researcher", "message": "hi"}
        return stream_response(
            frame({"conversation": "cv_1"}),
            frame({"text": "hel"}),
            frame({"text": "lo"}),
            frame({"done": {"stopReason": "end_turn"}}),
            frame({}, flags=2),
        )

    reply = client(Fake({"AgentService/InvokeAgent": invoke})).invoke_agent("researcher", "hi").collect()
    assert reply == agentbox.AgentReply("cv_1", "hello", "end_turn", "")


def test_search_and_lists() -> None:
    def search(request: httpx.Request) -> httpx.Response:
        assert request_message(request) == {
            "query": "agentcore",
            "maxResults": 3,
            "publishedAfter": "2026-01-01T00:00:00.000000Z",
        }
        return httpx.Response(200, json={"results": [{"title": "t", "url": "https://example.com"}]})

    fake = Fake(
        {
            "SearchService/Search": search,
            "ToolsetService/ListToolsets": lambda _: httpx.Response(
                200, json={"toolsets": [{"name": "public", "mcpPath": "/mcp/toolsets/public"}]}
            ),
            "AgentService/ListAgents": lambda _: httpx.Response(200, json={}),
            "AgentService/EndConversation": lambda r: httpx.Response(
                200, json={"sessionStopped": json.loads(r.content) == {"name": "helper", "conversation": "c0ffee"}}
            ),
            "BrowserService/ListBrowsers": lambda _: httpx.Response(
                200, json={"browsers": [{"browserId": "br_1", "state": 2, "control": "BROWSER_CONTROL_AGENT"}]}
            ),
        }
    )
    ab = client(fake)
    after = datetime(2026, 1, 1, tzinfo=timezone.utc)
    assert ab.search("agentcore", max_results=3, published_after=after)[0].url == "https://example.com"
    assert ab.list_toolsets()[0].mcp_path == "/mcp/toolsets/public"
    assert ab.list_agents() == []
    assert ab.end_conversation("helper", "c0ffee") is True
    browser = ab.list_browsers()[0]
    assert (browser.state, browser.control) == ("READY", "AGENT")


def test_token_provider() -> None:
    fetches = []

    def fetch() -> tuple[str, float]:
        fetches.append(1)
        return TOKEN, datetime.now(timezone.utc).timestamp() + 300

    provider = agentbox.CachedToken(fetch)
    assert [provider() for _ in range(3)] == [TOKEN] * 3
    assert len(fetches) == 1

    fake = Fake({})
    ab = agentbox.Client(BASE, lambda: "two words", http_client=httpx.Client(transport=httpx.MockTransport(fake)))
    with pytest.raises(ValueError):
        ab.list_boxes()
    assert fake.calls == 0


def test_base_url() -> None:
    for url in ("https://agentbox.example.com", "http://localhost:8080", "http://127.0.0.1:1/"):
        agentbox.Client(url, agentbox.StaticToken(TOKEN))
    for url in ("http://agentbox.example.com", "agentbox.example.com", "https://agentbox.example.com/?x=1"):
        with pytest.raises(ValueError):
            agentbox.Client(url, agentbox.StaticToken(TOKEN))
    agentbox.Client("http://agentbox.internal", agentbox.StaticToken(TOKEN), allow_insecure_http=True)


def test_async_client() -> None:
    def execute(_: httpx.Request) -> httpx.Response:
        return stream_response(frame({"event": {"stdout": "2\n"}}), frame({"event": {"exit": {}}}), frame({}, flags=2))

    fake = Fake(
        {
            "BoxService/CreateBox": lambda _: httpx.Response(200, json={"box": BOX}),
            "BoxService/ExecuteCode": execute,
            "BoxService/GetBox": lambda _: httpx.Response(404, json={"code": "not_found"}),
        }
    )

    async def token() -> str:
        return TOKEN

    async def main() -> None:
        http = httpx.AsyncClient(transport=httpx.MockTransport(fake))
        async with agentbox.AsyncClient(BASE, token, http_client=http) as ab:
            box = await ab.create_box("code", name="demo")
            result = await (await ab.execute_code(box.box_id, "print(1+1)")).collect()
            assert (result.stdout, result.exit_code) == ("2\n", 0)
            with pytest.raises(agentbox.NotFoundError):
                await ab.get_box("other")
        await http.aclose()

    asyncio.run(main())
