"""The wire protocol: Connect with JSON, shared by the sync and async clients.

Every call is ``POST {base}/agentbox.v1.{Service}/{Method}``. Unary calls send and receive a JSON
object. Server-streaming calls send one enveloped message (``application/connect+json``) and
receive enveloped messages: a 5-byte prefix (flags, big-endian length) and the JSON message. The
last envelope has flag 0x02 and holds ``{"error": ..., "metadata": ...}``.
"""

from __future__ import annotations

import ipaddress
import json
import struct
from collections.abc import Callable, Iterable, Mapping
from dataclasses import dataclass
from datetime import datetime, timedelta
from typing import Any, Generic, TypeVar
from urllib.parse import urlsplit

from ._errors import AgentboxError, StreamIncompleteError, error_from_end_stream
from ._types import (
    Agent,
    Box,
    Browser,
    File,
    FileInfo,
    LiveViewLink,
    SearchResult,
    Ticket,
    Toolset,
    format_duration,
    format_time,
    parse_time,
)

FLAG_COMPRESSED = 0x01
FLAG_END_STREAM = 0x02
MAX_FRAME = 16 << 20

LANGUAGES = {
    "python": "LANGUAGE_PYTHON",
    "javascript": "LANGUAGE_JAVASCRIPT",
    "typescript": "LANGUAGE_TYPESCRIPT",
}
TICKET_PURPOSES = {"shell": "BOX_TICKET_PURPOSE_SHELL", "port": "BOX_TICKET_PURPOSE_PORT"}


def check_base_url(base_url: str, allow_insecure_http: bool) -> str:
    """Validate the base URL: https, or http on localhost only (unless explicitly allowed)."""
    base = base_url.rstrip("/")
    u = urlsplit(base)
    if not u.hostname or u.query or u.fragment or u.username or u.password:
        raise ValueError("invalid base URL: expected https://host[:port][/path]")
    if u.scheme == "https":
        return base
    if u.scheme == "http":
        if allow_insecure_http or u.hostname == "localhost":
            return base
        try:
            if ipaddress.ip_address(u.hostname).is_loopback:
                return base
        except ValueError:
            pass
    raise ValueError("the base URL must use https (http is allowed for localhost only)")


def bearer(token: Any) -> str:
    """The Authorization header value. The token never appears in an exception."""
    if not isinstance(token, str):
        raise TypeError("the token provider must return a string")
    value: str = token.strip()
    if not value or any(c in value for c in " \t\r\n"):
        raise ValueError("the token provider returned an empty or malformed token")
    return "Bearer " + value


def envelope(message: Mapping[str, Any]) -> bytes:
    data = json.dumps(message, separators=(",", ":")).encode()
    return struct.pack(">BI", 0, len(data)) + data


class FrameDecoder:
    """Incrementally splits a Connect streaming body into messages."""

    def __init__(self) -> None:
        self._buf = bytearray()
        self.ended = False
        self.error: AgentboxError | None = None

    def feed(self, chunk: bytes) -> list[dict[str, Any]]:
        """Return the complete messages in the data so far. An error sent at the end of the
        stream is kept in ``error``; ``check`` raises it once these messages are handled."""
        self._buf += chunk
        out: list[dict[str, Any]] = []
        while not self.ended and len(self._buf) >= 5:
            flags, size = struct.unpack(">BI", self._buf[:5])
            if size > MAX_FRAME:
                raise AgentboxError(f"stream message of {size} bytes exceeds the limit")
            if len(self._buf) < 5 + size:
                break
            data = bytes(self._buf[5 : 5 + size])
            del self._buf[: 5 + size]
            if flags & FLAG_COMPRESSED:
                raise AgentboxError("the server sent a compressed message, which was not requested")
            msg = json.loads(data) if data else {}
            if flags & FLAG_END_STREAM:
                self.ended = True
                if isinstance(msg.get("error"), dict):
                    self.error = error_from_end_stream(msg["error"], msg.get("metadata"))
                break
            out.append(msg)
        return out

    def check(self) -> None:
        """Raise the error the server sent at the end of the stream, if any."""
        if self.error is not None:
            raise self.error

    def finish(self) -> None:
        """Call when the body is exhausted."""
        self.check()
        if not self.ended:
            raise StreamIncompleteError(
                "the stream ended before the server finished; the result is unknown and the call was not retried"
            )


T = TypeVar("T")


def _none(_: dict[str, Any]) -> None:
    return None


@dataclass(frozen=True)
class Call(Generic[T]):
    """One RPC: where it goes, what it sends and how to read the answer."""

    service: str
    method: str
    body: dict[str, Any]
    parse: Callable[[dict[str, Any]], T] = _none  # type: ignore[assignment]
    named_create: bool = False

    @property
    def path(self) -> str:
        return f"/agentbox.v1.{self.service}/{self.method}"


def _drop_empty(d: dict[str, Any]) -> dict[str, Any]:
    return {k: v for k, v in d.items() if v not in (None, "", [], False)}


def _box(d: dict[str, Any]) -> Box:
    if not isinstance(d.get("box"), dict):
        raise AgentboxError("the response has no box")
    return Box.from_json(d["box"])


def _browser(d: dict[str, Any]) -> Browser:
    if not isinstance(d.get("browser"), dict):
        raise AgentboxError("the response has no browser")
    return Browser.from_json(d["browser"])


def _language(language: str) -> str:
    try:
        return LANGUAGES[language.lower()]
    except KeyError:
        raise ValueError(f"language must be one of {sorted(LANGUAGES)}") from None


def _files(files: Iterable[File] | Mapping[str, str | bytes]) -> list[dict[str, Any]]:
    if isinstance(files, Mapping):
        files = [File(p, data=c) if isinstance(c, bytes) else File(p, text=c) for p, c in files.items()]
    return [f.to_json() for f in files]


def _time(value: datetime | None) -> str | None:
    return format_time(value) if value is not None else None


# --- Operations -------------------------------------------------------------------------------


def create_box(environment: str, name: str | None, idle_timeout: timedelta | float | None) -> Call[Box]:
    body = _drop_empty({"environment": environment, "name": name})
    if idle_timeout is not None:
        body["idleTimeout"] = format_duration(idle_timeout)
    return Call("BoxService", "CreateBox", body, _box, named_create=bool(name))


def get_box(box_id: str) -> Call[Box]:
    return Call("BoxService", "GetBox", {"boxId": box_id}, _box)


def list_boxes() -> Call[list[Box]]:
    return Call("BoxService", "ListBoxes", {}, lambda d: [Box.from_json(b) for b in d.get("boxes") or []])


def stop_box(box_id: str) -> Call[Box]:
    return Call("BoxService", "StopBox", {"boxId": box_id}, _box)


def execute_code(box_id: str, code: str, language: str, clear_context: bool) -> Call[None]:
    body: dict[str, Any] = {"boxId": box_id, "language": _language(language), "code": code}
    if clear_context:
        body["clearContext"] = True
    return Call("BoxService", "ExecuteCode", body)


def execute_command(box_id: str, command: str, timeout: timedelta | float | None) -> Call[None]:
    body: dict[str, Any] = {"boxId": box_id, "command": command}
    if timeout is not None:
        body["timeout"] = format_duration(timeout)
    return Call("BoxService", "ExecuteCommand", body)


def write_files(box_id: str, files: Iterable[File] | Mapping[str, str | bytes]) -> Call[None]:
    return Call("BoxService", "WriteFiles", {"boxId": box_id, "files": _files(files)})


def read_files(box_id: str, paths: Iterable[str]) -> Call[list[File]]:
    return Call(
        "BoxService",
        "ReadFiles",
        {"boxId": box_id, "paths": list(paths)},
        lambda d: [File.from_json(f) for f in d.get("files") or []],
    )


def list_files(box_id: str, path: str) -> Call[list[FileInfo]]:
    return Call(
        "BoxService",
        "ListFiles",
        _drop_empty({"boxId": box_id, "path": path}),
        lambda d: [FileInfo.from_json(f) for f in d.get("files") or []],
    )


def remove_files(box_id: str, paths: Iterable[str]) -> Call[None]:
    return Call("BoxService", "RemoveFiles", {"boxId": box_id, "paths": list(paths)})


def create_box_ticket(box_id: str, purpose: str, port: int | None) -> Call[Ticket]:
    if purpose not in TICKET_PURPOSES:
        raise ValueError(f"purpose must be one of {sorted(TICKET_PURPOSES)}")
    body: dict[str, Any] = {"boxId": box_id, "purpose": TICKET_PURPOSES[purpose]}
    if purpose == "port":
        if port is None:
            raise ValueError("a port ticket needs a port")
        body["port"] = port
    return Call(
        "BoxService",
        "CreateBoxTicket",
        body,
        lambda d: Ticket(url=d.get("url", ""), expire_time=parse_time(d.get("expireTime"))),
    )


def start_browser(environment: str | None, name: str | None, profile: str | None) -> Call[Browser]:
    body = _drop_empty({"environment": environment, "name": name, "profile": profile})
    return Call("BrowserService", "StartBrowser", body, _browser, named_create=bool(name))


def get_browser(browser_id: str) -> Call[Browser]:
    return Call("BrowserService", "GetBrowser", {"browserId": browser_id}, _browser)


def list_browsers() -> Call[list[Browser]]:
    return Call("BrowserService", "ListBrowsers", {}, lambda d: [Browser.from_json(b) for b in d.get("browsers") or []])


def stop_browser(browser_id: str, save_profile: str | None) -> Call[Browser]:
    body = _drop_empty({"browserId": browser_id, "saveProfile": save_profile})
    return Call("BrowserService", "StopBrowser", body, _browser)


def connect_browser(browser_id: str) -> Call[dict[str, Any]]:
    return Call("BrowserService", "ConnectBrowser", {"browserId": browser_id}, lambda d: d)


def create_browser_ticket(browser_id: str) -> Call[Ticket]:
    return Call(
        "BrowserService",
        "CreateBrowserTicket",
        {"browserId": browser_id},
        lambda d: Ticket(url=d.get("cdpUrl", ""), expire_time=parse_time(d.get("expireTime"))),
    )


def request_live_view(browser_id: str) -> Call[LiveViewLink]:
    return Call(
        "BrowserService",
        "RequestLiveView",
        {"browserId": browser_id},
        lambda d: LiveViewLink(view_page_url=d.get("viewPageUrl", ""), expire_time=parse_time(d.get("expireTime"))),
    )


def search(
    query: str,
    max_results: int | None,
    include_domains: Iterable[str] | None,
    exclude_domains: Iterable[str] | None,
    published_after: datetime | None,
    published_before: datetime | None,
    country: str | None,
) -> Call[list[SearchResult]]:
    body = _drop_empty(
        {
            "query": query,
            "maxResults": max_results,
            "includeDomains": list(include_domains or []),
            "excludeDomains": list(exclude_domains or []),
            "publishedAfter": _time(published_after),
            "publishedBefore": _time(published_before),
            "country": country,
        }
    )
    return Call("SearchService", "Search", body, lambda d: [SearchResult.from_json(r) for r in d.get("results") or []])


def list_agents() -> Call[list[Agent]]:
    return Call(
        "AgentService",
        "ListAgents",
        {},
        lambda d: [Agent(a.get("name", ""), a.get("description", "")) for a in d.get("agents") or []],
    )


def invoke_agent(name: str, message: str, conversation: str | None) -> Call[None]:
    return Call(
        "AgentService", "InvokeAgent", _drop_empty({"name": name, "message": message, "conversation": conversation})
    )


def end_conversation(name: str, conversation: str) -> Call[bool]:
    return Call(
        "AgentService",
        "EndConversation",
        {"name": name, "conversation": conversation},
        lambda d: bool(d.get("sessionStopped")),
    )


def list_toolsets() -> Call[list[Toolset]]:
    return Call(
        "ToolsetService",
        "ListToolsets",
        {},
        lambda d: [
            Toolset(t.get("name", ""), t.get("description", ""), t.get("mcpPath", "")) for t in d.get("toolsets") or []
        ],
    )
