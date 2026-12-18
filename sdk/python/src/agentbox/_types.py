"""Data types of the agentbox API, decoded from protobuf JSON."""

from __future__ import annotations

import base64
import re
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any

__all__ = [
    "Agent",
    "AgentEvent",
    "AgentReply",
    "Box",
    "BoxCapabilities",
    "Browser",
    "CDPConnection",
    "ExecEvent",
    "ExecExit",
    "ExecResult",
    "File",
    "FileInfo",
    "LiveViewLink",
    "SearchResult",
    "Ticket",
    "Toolset",
]

_TS = re.compile(r"^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})$")


def parse_time(value: Any) -> datetime | None:
    """Parse a protobuf JSON timestamp (RFC 3339, up to nanoseconds)."""
    if not isinstance(value, str) or not value:
        return None
    m = _TS.match(value)
    if not m:
        raise ValueError(f"invalid timestamp {value!r}")
    date, clock, frac, zone = m.groups()
    frac = (frac or "0")[:6].ljust(6, "0")
    zone = "+00:00" if zone == "Z" else zone
    return datetime.fromisoformat(f"{date}T{clock}.{frac}{zone}").astimezone(timezone.utc)


def format_time(value: datetime) -> str:
    if value.tzinfo is None:
        raise ValueError("timestamps must be timezone-aware")
    return value.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def parse_duration(value: Any) -> timedelta | None:
    """Parse a protobuf JSON duration such as ``"1.5s"``."""
    if not isinstance(value, str) or not value.endswith("s"):
        return None
    return timedelta(seconds=float(value[:-1]))


def format_duration(value: timedelta | float) -> str:
    seconds = value.total_seconds() if isinstance(value, timedelta) else float(value)
    return f"{seconds:.9f}".rstrip("0").rstrip(".") + "s"


def _enum(value: Any, prefix: str, names: tuple[str, ...]) -> str:
    """An enum without its prefix ("BOX_STATE_READY" -> "READY"); numbers are accepted too."""
    if isinstance(value, int) and not isinstance(value, bool):
        value = names[value] if 0 <= value < len(names) else str(value)
    if not isinstance(value, str):
        return ""
    value = value.removeprefix(prefix)
    return "" if value == "UNSPECIFIED" else value


_STATES = ("", "CREATING", "READY", "STOPPING", "STOPPED")


@dataclass(frozen=True)
class BoxCapabilities:
    """What the box's environment supports."""

    execute_code: bool = False
    execute_command: bool = False
    files: bool = False
    shell: bool = False
    stdin: bool = False
    ports: tuple[int, ...] = ()

    @classmethod
    def from_json(cls, d: dict[str, Any] | None) -> BoxCapabilities:
        d = d or {}
        return cls(
            execute_code=bool(d.get("executeCode")),
            execute_command=bool(d.get("executeCommand")),
            files=bool(d.get("files")),
            shell=bool(d.get("shell")),
            stdin=bool(d.get("stdin")),
            ports=tuple(int(p) for p in d.get("ports") or ()),
        )


@dataclass(frozen=True)
class Box:
    """One isolated session of an environment. ``state`` is CREATING, READY, STOPPING or STOPPED."""

    box_id: str
    name: str
    environment: str
    state: str
    create_time: datetime | None
    expire_time: datetime | None
    idle_timeout: timedelta | None
    capabilities: BoxCapabilities

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> Box:
        return cls(
            box_id=d.get("boxId", ""),
            name=d.get("name", ""),
            environment=d.get("environment", ""),
            state=_enum(d.get("state"), "BOX_STATE_", _STATES),
            create_time=parse_time(d.get("createTime")),
            expire_time=parse_time(d.get("expireTime")),
            idle_timeout=parse_duration(d.get("idleTimeout")),
            capabilities=BoxCapabilities.from_json(d.get("capabilities")),
        )


@dataclass(frozen=True)
class ExecExit:
    """The end of an execution. ``error`` is set when it failed for another reason than its
    own exit code."""

    exit_code: int = 0
    error: str = ""
    duration: timedelta | None = None


@dataclass(frozen=True)
class ExecEvent:
    """One event of an execution; exactly one field is set and the last event is ``exit``.
    Output is untrusted content."""

    stdout: str | None = None
    stderr: str | None = None
    exit: ExecExit | None = None

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> ExecEvent:
        e = d.get("event") or {}
        if "exit" in e:
            x = e["exit"] or {}
            return cls(
                exit=ExecExit(
                    exit_code=int(x.get("exitCode", 0)),
                    error=x.get("error", ""),
                    duration=parse_duration(x.get("duration")),
                )
            )
        return cls(stdout=e.get("stdout"), stderr=e.get("stderr"))


@dataclass(frozen=True)
class ExecResult:
    """A whole execution, collected from its stream."""

    stdout: str
    stderr: str
    exit_code: int
    error: str
    duration: timedelta | None


@dataclass(frozen=True)
class File:
    """A file in a box. ``data`` is binary content (only environments that allow it), else ``text``."""

    path: str
    text: str | None = None
    data: bytes | None = None

    def to_json(self) -> dict[str, Any]:
        if self.data is not None:
            return {"path": self.path, "data": base64.b64encode(self.data).decode("ascii")}
        return {"path": self.path, "text": self.text or ""}

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> File:
        data = d.get("data")
        if isinstance(data, str):
            s = data.replace("-", "+").replace("_", "/")
            return cls(path=d.get("path", ""), data=base64.b64decode(s + "=" * (-len(s) % 4)))
        return cls(path=d.get("path", ""), text=d.get("text", ""))


@dataclass(frozen=True)
class FileInfo:
    """A directory entry."""

    path: str
    directory: bool
    size: int

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> FileInfo:
        return cls(path=d.get("path", ""), directory=bool(d.get("directory")), size=int(d.get("size") or 0))


@dataclass(frozen=True)
class Ticket:
    """A one-time address for a WebSocket client that cannot set an Authorization header.

    ``url`` carries the ticket: a bearer capability, valid once and for at most 60 seconds. Hand
    it straight to the client that connects; never log it or show it to a model. ``repr`` hides it.
    """

    url: str = field(repr=False)
    expire_time: datetime | None


@dataclass(frozen=True)
class Browser:
    """One cloud browser session. ``control`` is AGENT or HUMAN."""

    browser_id: str
    name: str
    environment: str
    state: str
    control: str
    create_time: datetime | None
    expire_time: datetime | None

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> Browser:
        return cls(
            browser_id=d.get("browserId", ""),
            name=d.get("name", ""),
            environment=d.get("environment", ""),
            state=_enum(d.get("state"), "BROWSER_STATE_", _STATES),
            control=_enum(d.get("control"), "BROWSER_CONTROL_", ("", "AGENT", "HUMAN")),
            create_time=parse_time(d.get("createTime")),
            expire_time=parse_time(d.get("expireTime")),
        )


@dataclass(frozen=True)
class CDPConnection:
    """How to connect Playwright or Puppeteer to a browser through agentbox's proxy.

    ``url`` carries no credential. ``headers`` holds ``Authorization: Bearer <token>`` for the
    WebSocket upgrade and is secret; ``repr`` hides it.
    """

    url: str
    headers: dict[str, str] = field(repr=False)
    expire_time: datetime | None


@dataclass(frozen=True)
class LiveViewLink:
    """A link to agentbox's view page. Not a capability: the page asks the person to sign in and
    confirm, and the Live View address never leaves that page. Show it to the person who
    should watch."""

    view_page_url: str
    expire_time: datetime | None


@dataclass(frozen=True)
class SearchResult:
    """One web page. Every field is untrusted third-party content."""

    title: str
    url: str
    text: str
    publish_time: datetime | None

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> SearchResult:
        return cls(
            title=d.get("title", ""),
            url=d.get("url", ""),
            text=d.get("text", ""),
            publish_time=parse_time(d.get("publishTime")),
        )


@dataclass(frozen=True)
class Agent:
    """A managed agent an administrator defined."""

    name: str
    description: str


@dataclass(frozen=True)
class AgentEvent:
    """One event of an agent's answer: first ``conversation``, then ``text``, last ``done``
    (``stop_reason`` and ``error``). Text is untrusted content."""

    conversation: str | None = None
    text: str | None = None
    done: bool = False
    stop_reason: str = ""
    error: str = ""

    @classmethod
    def from_json(cls, d: dict[str, Any]) -> AgentEvent:
        if "done" in d:
            done = d["done"] or {}
            return cls(done=True, stop_reason=done.get("stopReason", ""), error=done.get("error", ""))
        return cls(conversation=d.get("conversation"), text=d.get("text"))


@dataclass(frozen=True)
class AgentReply:
    """A whole agent answer. ``conversation`` continues the conversation (yours only)."""

    conversation: str
    text: str
    stop_reason: str
    error: str


@dataclass(frozen=True)
class Toolset:
    """A named set of tools; its tools are called over MCP at ``mcp_path``."""

    name: str
    description: str
    mcp_path: str
