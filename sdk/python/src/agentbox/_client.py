"""The sync and async agentbox clients."""

from __future__ import annotations

import asyncio
import inspect
import json
import time
from collections.abc import AsyncIterator, Iterable, Iterator, Mapping
from datetime import datetime, timedelta
from typing import Any, Generic, TypeVar

import httpx

from . import _protocol as p
from . import _streams as s
from ._errors import AgentboxError, StreamIncompleteError, UnavailableError, error_from_response
from ._tokens import AsyncTokenProvider, TokenProvider
from ._types import (
    Agent,
    AgentEvent,
    AgentReply,
    Box,
    Browser,
    CDPConnection,
    ExecEvent,
    ExecResult,
    File,
    FileInfo,
    LiveViewLink,
    SearchResult,
    Ticket,
    Toolset,
    parse_time,
)

__all__ = ["AgentStream", "AsyncAgentStream", "AsyncClient", "AsyncExecStream", "Client", "ExecStream"]

VERSION = "0.1.0"
_USER_AGENT = f"agentbox-python/{VERSION}"
_MAX_ERROR_BODY = 64 << 10
_MAX_RETRY_WAIT = 30.0
_UNARY_TIMEOUT = httpx.Timeout(60.0, connect=10.0)
# Executions and agent answers may take long: no read timeout, bound them with your own deadline.
_STREAM_TIMEOUT = httpx.Timeout(60.0, connect=10.0, read=None)

E = TypeVar("E")


def _headers(auth: str, content_type: str, user_agent: str) -> dict[str, str]:
    return {
        "Authorization": auth,
        "Content-Type": content_type,
        "Connect-Protocol-Version": "1",
        "User-Agent": user_agent,
    }


def _retry_wait(err: AgentboxError, attempt: int) -> float:
    wait = err.retry_after if err.retry_after else float(2**attempt)
    return min(wait, _MAX_RETRY_WAIT)


def _collect_exec(events: Iterable[ExecEvent]) -> ExecResult:
    out: list[str] = []
    err: list[str] = []
    exit_ = None
    for e in events:
        if e.stdout is not None:
            out.append(e.stdout)
        elif e.stderr is not None:
            err.append(e.stderr)
        elif e.exit is not None:
            exit_ = e.exit
    if exit_ is None:
        raise StreamIncompleteError("the execution ended without an exit event; its result is unknown")
    return ExecResult("".join(out), "".join(err), exit_.exit_code, exit_.error, exit_.duration)


def _collect_agent(events: Iterable[AgentEvent]) -> AgentReply:
    conversation, text = "", []
    done = None
    for e in events:
        if e.conversation is not None:
            conversation = e.conversation
        elif e.text is not None:
            text.append(e.text)
        elif e.done:
            done = e
    if done is None:
        raise StreamIncompleteError("the agent's answer ended without a done event; its result is unknown")
    return AgentReply(conversation, "".join(text), done.stop_reason, done.error)


# --- Streams ----------------------------------------------------------------------------------


class _Stream(Generic[E]):
    _decode: Any

    def __init__(self, response: httpx.Response) -> None:
        self._response = response

    def __iter__(self) -> Iterator[E]:
        decoder = p.FrameDecoder()
        try:
            for chunk in self._response.iter_bytes():
                for msg in decoder.feed(chunk):
                    yield self._decode(msg)
                decoder.check()
            decoder.finish()
        except httpx.HTTPError as exc:
            raise StreamIncompleteError(f"the stream broke ({type(exc).__name__}); the result is unknown") from exc
        finally:
            self._response.close()

    def close(self) -> None:
        self._response.close()

    def __enter__(self) -> _Stream[E]:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


class ExecStream(_Stream[ExecEvent]):
    """The events of one execution. Iterate it, or call ``collect()``. Never retried."""

    _decode = staticmethod(ExecEvent.from_json)

    def collect(self) -> ExecResult:
        """Read the whole execution: stdout, stderr, exit code."""
        return _collect_exec(self)


class AgentStream(_Stream[AgentEvent]):
    """The events of one agent invocation. Iterate it, or call ``collect()``. Never retried."""

    _decode = staticmethod(AgentEvent.from_json)

    def collect(self) -> AgentReply:
        return _collect_agent(self)


class _AsyncStream(Generic[E]):
    _decode: Any

    def __init__(self, response: httpx.Response) -> None:
        self._response = response

    async def __aiter__(self) -> AsyncIterator[E]:
        decoder = p.FrameDecoder()
        try:
            async for chunk in self._response.aiter_bytes():
                for msg in decoder.feed(chunk):
                    yield self._decode(msg)
                decoder.check()
            decoder.finish()
        except httpx.HTTPError as exc:
            raise StreamIncompleteError(f"the stream broke ({type(exc).__name__}); the result is unknown") from exc
        finally:
            await self._response.aclose()

    async def aclose(self) -> None:
        await self._response.aclose()

    async def __aenter__(self) -> _AsyncStream[E]:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    async def _events(self) -> list[E]:
        return [e async for e in self]


class AsyncExecStream(_AsyncStream[ExecEvent]):
    """The events of one execution (async). Never retried."""

    _decode = staticmethod(ExecEvent.from_json)

    async def collect(self) -> ExecResult:
        return _collect_exec(await self._events())


class AsyncAgentStream(_AsyncStream[AgentEvent]):
    """The events of one agent invocation (async). Never retried."""

    _decode = staticmethod(AgentEvent.from_json)

    async def collect(self) -> AgentReply:
        return _collect_agent(await self._events())


# --- Clients ----------------------------------------------------------------------------------


class _Base:
    def __init__(
        self,
        base_url: str,
        create_retries: int,
        user_agent: str | None,
        allow_insecure_http: bool,
        websocket_options: Mapping[str, Any] | None,
    ) -> None:
        self.base_url = p.check_base_url(base_url, allow_insecure_http)
        self._ws_options = dict(websocket_options or {})
        self._create_retries = max(create_retries, 0)
        self._user_agent = f"{user_agent} {_USER_AGENT}" if user_agent else _USER_AGENT

    def _request(
        self, http: httpx.Client | httpx.AsyncClient, call: p.Call[Any], auth: str, stream: bool
    ) -> httpx.Request:
        if stream:
            return http.build_request(
                "POST",
                self.base_url + call.path,
                content=p.envelope(call.body),
                headers=_headers(auth, "application/connect+json", self._user_agent),
                timeout=_STREAM_TIMEOUT,
            )
        return http.build_request(
            "POST",
            self.base_url + call.path,
            content=json.dumps(call.body).encode(),
            headers=_headers(auth, "application/json", self._user_agent),
            timeout=_UNARY_TIMEOUT,
        )

    @staticmethod
    def _parse(call: p.Call[E], response: httpx.Response) -> E:
        try:
            data = response.json() if response.content else {}
        except ValueError as exc:
            raise AgentboxError(f"{call.method}: the response is not JSON") from exc
        return call.parse(data)

    @staticmethod
    def _cdp(data: dict[str, Any], auth: str) -> CDPConnection:
        return CDPConnection(
            url=data.get("cdpUrl", ""), headers={"Authorization": auth}, expire_time=parse_time(data.get("expireTime"))
        )


class Client(_Base):
    """A synchronous agentbox client.

    Args:
        base_url: the agentbox deployment, for example ``"https://agentbox.example.com"``.
        token: called for every request; returns a JWT access token issued for agentbox.
        http_client: an ``httpx.Client`` to use (for proxies, custom CAs or tests).
        create_retries: how many times a *named* create_box / start_browser answered with
            ``UnavailableError`` is retried. Nothing else is retried, executions in particular.
        user_agent: an application name prefixed to the User-Agent header.
        allow_insecure_http: allow ``http://`` on a host other than localhost. The token is then
            sent unencrypted.
        websocket_options: extra arguments for ``websockets`` ``connect`` (``ssl``, ``proxy``),
            used by ``shell`` and ``execute_command_stream``, which do not go through httpx.

    The client identifies nobody: whoever the token names is the caller.
    """

    def __init__(
        self,
        base_url: str,
        token: TokenProvider,
        *,
        http_client: httpx.Client | None = None,
        create_retries: int = 3,
        user_agent: str | None = None,
        allow_insecure_http: bool = False,
        websocket_options: Mapping[str, Any] | None = None,
    ) -> None:
        super().__init__(base_url, create_retries, user_agent, allow_insecure_http, websocket_options)
        if not callable(token):
            raise TypeError("token must be a callable that returns an access token")
        self._token = token
        self._own_http = http_client is None
        self._http = http_client or httpx.Client(follow_redirects=False)

    def close(self) -> None:
        if self._own_http:
            self._http.close()

    def __enter__(self) -> Client:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def _auth(self) -> str:
        return p.bearer(self._token())

    def _send(self, call: p.Call[Any], stream: bool = False) -> httpx.Response:
        response = self._http.send(self._request(self._http, call, self._auth(), stream), stream=stream)
        if response.status_code != 200:
            try:
                body = response.read()[:_MAX_ERROR_BODY]
            finally:
                response.close()
            raise error_from_response(response.status_code, response.headers, body)
        return response

    def _unary(self, call: p.Call[E]) -> E:
        for attempt in range(self._create_retries + 1):
            try:
                return self._parse(call, self._send(call))
            except UnavailableError as err:
                if not call.named_create or attempt == self._create_retries:
                    raise
                time.sleep(_retry_wait(err, attempt))
        raise AssertionError("unreachable")

    # Boxes

    def create_box(
        self, environment: str = "code", *, name: str | None = None, idle_timeout: timedelta | float | None = None
    ) -> Box:
        """Create a box in an admin-defined environment. With ``name`` the call is safe to retry."""
        return self._unary(p.create_box(environment, name, idle_timeout))

    def get_box(self, box_id: str) -> Box:
        return self._unary(p.get_box(box_id))

    def list_boxes(self) -> list[Box]:
        return self._unary(p.list_boxes())

    def stop_box(self, box_id: str) -> Box:
        return self._unary(p.stop_box(box_id))

    def execute_code(
        self, box_id: str, code: str, *, language: str = "python", clear_context: bool = False
    ) -> ExecStream:
        """Run code in the box's interpreter and stream its output. Never retried."""
        return ExecStream(self._send(p.execute_code(box_id, code, language, clear_context), stream=True))

    def execute_command(self, box_id: str, command: str, *, timeout: timedelta | float | None = None) -> ExecStream:
        """Run a shell command in the box and stream its output. Never retried."""
        return ExecStream(self._send(p.execute_command(box_id, command, timeout), stream=True))

    def write_files(self, box_id: str, files: Iterable[File] | Mapping[str, str | bytes]) -> None:
        """Write files: a list of File, or a mapping of path to text (str) or binary (bytes)."""
        self._unary(p.write_files(box_id, files))

    def read_files(self, box_id: str, paths: Iterable[str]) -> list[File]:
        return self._unary(p.read_files(box_id, paths))

    def list_files(self, box_id: str, path: str = "") -> list[FileInfo]:
        return self._unary(p.list_files(box_id, path))

    def remove_files(self, box_id: str, paths: Iterable[str]) -> None:
        self._unary(p.remove_files(box_id, paths))

    def execute_command_stream(
        self, box_id: str, command: str, *, timeout: timedelta | float | None = None
    ) -> s.CommandStream:
        """Run a shell command and feed its standard input while it runs. Never retried.

        Only environments with the ``stdin`` capability take it; the others end the stream with
        ``FailedPreconditionError`` (see ``is_stdin_not_supported``): use ``execute_command``.
        Needs ``agentbox[streams]``.
        """
        first = s.command_start(box_id, command, timeout)
        return s.CommandStream(self._call("ExecuteCommandStream", first))

    def shell(self, box_id: str, *, cols: int | None = None, rows: int | None = None) -> s.Shell:
        """Open the interactive shell of the box. Needs ``agentbox[streams]``."""
        return s.Shell(self._call("Shell", s.shell_start(box_id, cols, rows)))

    def _call(self, method: str, first: dict[str, Any]) -> Any:
        return s.open_call(self.base_url, method, self._auth(), first, self._user_agent, self._ws_options)

    def create_box_ticket(self, box_id: str, port: int) -> Ticket:
        """A one-time ticket for a WebSocket client that cannot set headers, to reach a port of
        the box."""
        return self._unary(p.create_box_ticket(box_id, port))

    # Browsers

    def start_browser(
        self, environment: str | None = None, *, name: str | None = None, profile: str | None = None
    ) -> Browser:
        return self._unary(p.start_browser(environment, name, profile))

    def get_browser(self, browser_id: str) -> Browser:
        return self._unary(p.get_browser(browser_id))

    def list_browsers(self) -> list[Browser]:
        return self._unary(p.list_browsers())

    def stop_browser(self, browser_id: str, *, save_profile: str | None = None) -> Browser:
        return self._unary(p.stop_browser(browser_id, save_profile))

    def connect_browser(self, browser_id: str) -> CDPConnection:
        """The CDP proxy address and the headers to send with the WebSocket upgrade."""
        data = self._unary(p.connect_browser(browser_id))
        return self._cdp(data, self._auth())

    def create_browser_ticket(self, browser_id: str) -> Ticket:
        return self._unary(p.create_browser_ticket(browser_id))

    def request_live_view(self, browser_id: str) -> LiveViewLink:
        return self._unary(p.request_live_view(browser_id))

    # Search, agents, toolsets

    def search(
        self,
        query: str,
        *,
        max_results: int | None = None,
        include_domains: Iterable[str] | None = None,
        exclude_domains: Iterable[str] | None = None,
        published_after: datetime | None = None,
        published_before: datetime | None = None,
        country: str | None = None,
    ) -> list[SearchResult]:
        """Search the web. Results are untrusted third-party content."""
        return self._unary(
            p.search(query, max_results, include_domains, exclude_domains, published_after, published_before, country)
        )

    def list_agents(self) -> list[Agent]:
        return self._unary(p.list_agents())

    def invoke_agent(self, name: str, message: str, *, conversation: str | None = None) -> AgentStream:
        """Send one message to a managed agent and stream its answer. Never retried."""
        return AgentStream(self._send(p.invoke_agent(name, message, conversation), stream=True))

    def end_conversation(self, name: str, conversation: str) -> bool:
        """End a conversation with a managed agent when it is done.

        The handle stops being valid, a turn still running on it is cancelled and the agent's
        session is stopped. Returns whether the session was stopped now; when it was not, the
        conversation is ended all the same and the session ends at its idle timeout. Ending a
        conversation twice is not an error.
        """
        return self._unary(p.end_conversation(name, conversation))

    def list_toolsets(self) -> list[Toolset]:
        return self._unary(p.list_toolsets())


class AsyncClient(_Base):
    """The asyncio version of Client; the same arguments and methods, as coroutines.

    ``token`` may be a plain or a coroutine function.
    """

    def __init__(
        self,
        base_url: str,
        token: AsyncTokenProvider,
        *,
        http_client: httpx.AsyncClient | None = None,
        create_retries: int = 3,
        user_agent: str | None = None,
        allow_insecure_http: bool = False,
        websocket_options: Mapping[str, Any] | None = None,
    ) -> None:
        super().__init__(base_url, create_retries, user_agent, allow_insecure_http, websocket_options)
        if not callable(token):
            raise TypeError("token must be a callable that returns an access token")
        self._token = token
        self._own_http = http_client is None
        self._http = http_client or httpx.AsyncClient(follow_redirects=False)

    async def aclose(self) -> None:
        if self._own_http:
            await self._http.aclose()

    async def __aenter__(self) -> AsyncClient:
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    async def _auth(self) -> str:
        token = self._token()
        if inspect.isawaitable(token):
            token = await token
        return p.bearer(token)

    async def _send(self, call: p.Call[Any], stream: bool = False) -> httpx.Response:
        request = self._request(self._http, call, await self._auth(), stream)
        response = await self._http.send(request, stream=stream)
        if response.status_code != 200:
            try:
                body = (await response.aread())[:_MAX_ERROR_BODY]
            finally:
                await response.aclose()
            raise error_from_response(response.status_code, response.headers, body)
        return response

    async def _unary(self, call: p.Call[E]) -> E:
        for attempt in range(self._create_retries + 1):
            try:
                return self._parse(call, await self._send(call))
            except UnavailableError as err:
                if not call.named_create or attempt == self._create_retries:
                    raise
                await asyncio.sleep(_retry_wait(err, attempt))
        raise AssertionError("unreachable")

    async def create_box(
        self, environment: str = "code", *, name: str | None = None, idle_timeout: timedelta | float | None = None
    ) -> Box:
        return await self._unary(p.create_box(environment, name, idle_timeout))

    async def get_box(self, box_id: str) -> Box:
        return await self._unary(p.get_box(box_id))

    async def list_boxes(self) -> list[Box]:
        return await self._unary(p.list_boxes())

    async def stop_box(self, box_id: str) -> Box:
        return await self._unary(p.stop_box(box_id))

    async def execute_code(
        self, box_id: str, code: str, *, language: str = "python", clear_context: bool = False
    ) -> AsyncExecStream:
        return AsyncExecStream(await self._send(p.execute_code(box_id, code, language, clear_context), stream=True))

    async def execute_command(
        self, box_id: str, command: str, *, timeout: timedelta | float | None = None
    ) -> AsyncExecStream:
        return AsyncExecStream(await self._send(p.execute_command(box_id, command, timeout), stream=True))

    async def write_files(self, box_id: str, files: Iterable[File] | Mapping[str, str | bytes]) -> None:
        await self._unary(p.write_files(box_id, files))

    async def read_files(self, box_id: str, paths: Iterable[str]) -> list[File]:
        return await self._unary(p.read_files(box_id, paths))

    async def list_files(self, box_id: str, path: str = "") -> list[FileInfo]:
        return await self._unary(p.list_files(box_id, path))

    async def remove_files(self, box_id: str, paths: Iterable[str]) -> None:
        await self._unary(p.remove_files(box_id, paths))

    async def execute_command_stream(
        self, box_id: str, command: str, *, timeout: timedelta | float | None = None
    ) -> s.AsyncCommandStream:
        """See ``Client.execute_command_stream``."""
        first = s.command_start(box_id, command, timeout)
        return s.AsyncCommandStream(await self._call("ExecuteCommandStream", first))

    async def shell(self, box_id: str, *, cols: int | None = None, rows: int | None = None) -> s.AsyncShell:
        """See ``Client.shell``."""
        return s.AsyncShell(await self._call("Shell", s.shell_start(box_id, cols, rows)))

    async def _call(self, method: str, first: dict[str, Any]) -> Any:
        auth = await self._auth()
        return await s.open_async_call(self.base_url, method, auth, first, self._user_agent, self._ws_options)

    async def create_box_ticket(self, box_id: str, port: int) -> Ticket:
        return await self._unary(p.create_box_ticket(box_id, port))

    async def start_browser(
        self, environment: str | None = None, *, name: str | None = None, profile: str | None = None
    ) -> Browser:
        return await self._unary(p.start_browser(environment, name, profile))

    async def get_browser(self, browser_id: str) -> Browser:
        return await self._unary(p.get_browser(browser_id))

    async def list_browsers(self) -> list[Browser]:
        return await self._unary(p.list_browsers())

    async def stop_browser(self, browser_id: str, *, save_profile: str | None = None) -> Browser:
        return await self._unary(p.stop_browser(browser_id, save_profile))

    async def connect_browser(self, browser_id: str) -> CDPConnection:
        data = await self._unary(p.connect_browser(browser_id))
        return self._cdp(data, await self._auth())

    async def create_browser_ticket(self, browser_id: str) -> Ticket:
        return await self._unary(p.create_browser_ticket(browser_id))

    async def request_live_view(self, browser_id: str) -> LiveViewLink:
        return await self._unary(p.request_live_view(browser_id))

    async def search(
        self,
        query: str,
        *,
        max_results: int | None = None,
        include_domains: Iterable[str] | None = None,
        exclude_domains: Iterable[str] | None = None,
        published_after: datetime | None = None,
        published_before: datetime | None = None,
        country: str | None = None,
    ) -> list[SearchResult]:
        return await self._unary(
            p.search(query, max_results, include_domains, exclude_domains, published_after, published_before, country)
        )

    async def list_agents(self) -> list[Agent]:
        return await self._unary(p.list_agents())

    async def invoke_agent(self, name: str, message: str, *, conversation: str | None = None) -> AsyncAgentStream:
        return AsyncAgentStream(await self._send(p.invoke_agent(name, message, conversation), stream=True))

    async def end_conversation(self, name: str, conversation: str) -> bool:
        """End a conversation with a managed agent when it is done. See ``Client.end_conversation``."""
        return await self._unary(p.end_conversation(name, conversation))

    async def list_toolsets(self) -> list[Toolset]:
        return await self._unary(p.list_toolsets())
