"""The few agentbox HTTP calls the playground makes itself.

The model reaches agentbox over MCP; these calls are for what the playground does with the
same delegated token: fetch a file out of a box to show it; start, connect and watch a
cloud browser; and the lifecycle of what a conversation opens (create its box, list what
is still open, close it).

The first group are unary Connect calls with JSON,
``POST <agentbox>/agentbox.v1.<Service>/<Method>``; the lifecycle calls use the REST paths
of the same RPCs (protos/agentbox/v1 in the repository), the ones docs/usage.md names under
"Closing what you opened":

    POST /v1/boxes                                        create a box (by name: the same one again)
    GET  /v1/boxes, GET /v1/browsers                      what is not stopped yet
    POST /v1/boxes/{id}:stop, /v1/browsers/{id}:stop      close one
    POST /v1/agents/{name}/conversations/{handle}:end     end a conversation with a managed agent

The repository's Python SDK (sdk/python) offers the same calls and more. It is not used
here only because this backend is built from its own directory with a hashed lockfile, and
a path dependency does not fit that.
"""

from __future__ import annotations

import base64
import json
import struct
from dataclasses import dataclass
from typing import Any
from urllib.parse import quote

import httpx

DEFAULT_TIMEOUT_SECONDS = 60.0
# A box of a custom image starts a container: that can take longer than an ordinary call.
CREATE_TIMEOUT_SECONDS = 180.0
# Closing happens at sign-out and at shutdown too, where nobody waits long.
CLOSE_TIMEOUT_SECONDS = 20.0

# The Connect code of an HTTP status, for an answer of the REST paths that carries none.
_STATUS_CODES = {
    400: "invalid_argument",
    401: "unauthenticated",
    403: "permission_denied",
    404: "not_found",
    409: "already_exists",
    429: "resource_exhausted",
    501: "unimplemented",
    503: "unavailable",
}
_OPEN_STATES = {"CREATING": "starting", "READY": "open", "STOPPING": "closing"}
_STATE_NUMBERS = {1: "CREATING", 2: "READY", 3: "STOPPING"}


class AgentboxError(Exception):
    """agentbox refused a call. ``code`` is the Connect code, for example ``not_found``."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(f"{code}: {message}")
        self.code = code


@dataclass(frozen=True, slots=True)
class Listed:
    """A box or a browser as agentbox lists it."""

    resource_id: str
    name: str
    # "starting", "open" or "closing"; "" for one that has ended.
    state: str
    # RFC 3339, as agentbox wrote it; "" when it did not.
    create_time: str

    @property
    def usable(self) -> bool:
        return self.state in ("starting", "open")


def _listed(item: object, id_field: str) -> Listed:
    record: dict[str, Any] = item if isinstance(item, dict) else {}
    # `BOX_STATE_READY`, `BROWSER_STATE_READY`: the last word is the state. A server that
    # writes enums as numbers is read as well (both enums number their states alike).
    raw = record.get("state", "")
    state = _STATE_NUMBERS.get(raw, "") if isinstance(raw, int) else str(raw).rsplit("_", 1)[-1]
    return Listed(
        resource_id=str(record.get(id_field, "")),
        name=str(record.get("name", "")),
        state=_OPEN_STATES.get(state, ""),
        create_time=str(record.get("createTime", "")),
    )


class AgentboxClient:
    """agentbox for one user: every call carries the delegated token and nothing else."""

    def __init__(self, http: httpx.AsyncClient, base_url: str, token: str) -> None:
        self._http = http
        self._base = base_url.rstrip("/")
        self._token = token

    @property
    def mcp_url(self) -> str:
        return f"{self._base}/mcp"

    def toolset_mcp_url(self, toolset: str) -> str:
        """The MCP entrance of one toolset: the tools of a gateway behind agentbox."""
        return f"{self._base}/mcp/toolsets/{quote(toolset, safe='')}"

    @property
    def authorization(self) -> str:
        """The Authorization header value, for the MCP entrance and the CDP proxy."""
        return f"Bearer {self._token}"

    async def _call(self, service: str, method: str, body: dict[str, Any]) -> dict[str, Any]:
        try:
            response = await self._http.post(
                f"{self._base}/agentbox.v1.{service}/{method}",
                json=body,
                headers={"Authorization": self.authorization},
                timeout=DEFAULT_TIMEOUT_SECONDS,
            )
        except httpx.HTTPError as exc:
            raise AgentboxError("unavailable", f"agentbox cannot be reached ({type(exc).__name__})") from None
        try:
            answer: object = response.json()
        except ValueError:
            answer = None
        if not isinstance(answer, dict):
            raise AgentboxError("unknown", f"agentbox answered HTTP {response.status_code}")
        if response.status_code != 200:
            raise AgentboxError(str(answer.get("code") or "unknown"), str(answer.get("message") or "")[:300])
        return answer

    async def _rest(
        self, method: str, path: str, body: dict[str, Any] | None = None, *, timeout: float = DEFAULT_TIMEOUT_SECONDS
    ) -> dict[str, Any]:
        """One call of the REST paths. The code of a refusal is taken from the HTTP status."""
        try:
            response = await self._http.request(
                method,
                f"{self._base}{path}",
                json=body,
                headers={"Authorization": self.authorization},
                timeout=timeout,
            )
        except httpx.HTTPError as exc:
            raise AgentboxError("unavailable", f"agentbox cannot be reached ({type(exc).__name__})") from None
        try:
            answer: object = response.json()
        except ValueError:
            answer = None
        if response.status_code != 200:
            code = _STATUS_CODES.get(response.status_code, "unavailable" if response.status_code >= 500 else "unknown")
            message = str(answer.get("message") or "") if isinstance(answer, dict) else ""
            raise AgentboxError(code, message[:300] or f"agentbox answered HTTP {response.status_code}")
        return answer if isinstance(answer, dict) else {}

    # ── what a conversation opens, and closing it ───────────────────────────────

    async def create_box(self, environment: str, name: str) -> Listed:
        """Create a box (BoxService/CreateBox). With a name that exists it is the same box again."""
        answer = await self._rest(
            "POST", "/v1/boxes", {"environment": environment, "name": name}, timeout=CREATE_TIMEOUT_SECONDS
        )
        return _listed(answer.get("box"), "boxId")

    async def list_boxes(self) -> list[Listed]:
        """The caller's boxes that are not stopped yet: of every conversation and every client."""
        answer = await self._rest("GET", "/v1/boxes")
        return [_listed(item, "boxId") for item in answer.get("boxes") or []]

    async def list_browsers(self) -> list[Listed]:
        answer = await self._rest("GET", "/v1/browsers")
        return [_listed(item, "browserId") for item in answer.get("browsers") or []]

    async def stop_box(self, box_id: str) -> None:
        await self._rest("POST", f"/v1/boxes/{quote(box_id, safe='')}:stop", {}, timeout=CLOSE_TIMEOUT_SECONDS)

    async def stop_browser(self, browser_id: str) -> None:
        await self._rest("POST", f"/v1/browsers/{quote(browser_id, safe='')}:stop", {}, timeout=CLOSE_TIMEOUT_SECONDS)

    async def end_conversation(self, agent: str, handle: str) -> None:
        """End a conversation with a managed agent (AgentService/EndConversation)."""
        path = f"/v1/agents/{quote(agent, safe='')}/conversations/{quote(handle, safe='')}:end"
        await self._rest("POST", path, {}, timeout=CLOSE_TIMEOUT_SECONDS)

    # ── what the agent's own tools call ─────────────────────────────────────────

    async def read_file(self, box_id: str, path: str) -> bytes:
        """One file of a box, text or binary (BoxService/ReadFiles)."""
        answer = await self._call("BoxService", "ReadFiles", {"boxId": box_id, "paths": [path]})
        files = answer.get("files") or []
        if not files:
            raise AgentboxError("not_found", f"{path} is not in the box")
        file: dict[str, Any] = files[0]
        if "data" in file:
            return base64.b64decode(file["data"])
        return str(file.get("text", "")).encode()

    # ── the desktop of a custom-image box, for the person ───────────────────────

    async def run_command(self, box_id: str, command: str, *, timeout_seconds: int = 60) -> tuple[int, str]:
        """Run a command in a box to its end (BoxService/ExecuteCommand): exit code and stdout.

        The call is a Connect server stream: one enveloped JSON request, enveloped JSON
        events back (a 5-byte prefix: flags and the length), the last with flag 0x02.
        """
        body = json.dumps({"boxId": box_id, "command": command, "timeout": f"{timeout_seconds}s"}).encode()
        try:
            response = await self._http.post(
                f"{self._base}/agentbox.v1.BoxService/ExecuteCommand",
                content=struct.pack(">BI", 0, len(body)) + body,
                headers={
                    "Authorization": self.authorization,
                    "Content-Type": "application/connect+json",
                    "Connect-Protocol-Version": "1",
                },
                timeout=timeout_seconds + 30.0,
            )
        except httpx.HTTPError as exc:
            raise AgentboxError("unavailable", f"agentbox cannot be reached ({type(exc).__name__})") from None
        if response.status_code != 200:
            code = _STATUS_CODES.get(response.status_code, "unavailable" if response.status_code >= 500 else "unknown")
            raise AgentboxError(code, f"agentbox answered HTTP {response.status_code}")
        data: bytes = response.content
        out: list[str] = []
        exit_code: int | None = None
        while len(data) >= 5:
            flags, size = struct.unpack(">BI", data[:5])
            frame, data = data[5 : 5 + size], data[5 + size :]
            try:
                message: object = json.loads(frame) if frame else {}
            except ValueError:
                raise AgentboxError("unknown", "agentbox sent a stream that cannot be read") from None
            if not isinstance(message, dict):
                continue
            if flags & 0x02:
                error = message.get("error")
                if isinstance(error, dict):
                    raise AgentboxError(str(error.get("code") or "unknown"), str(error.get("message") or "")[:300])
                break
            event = message.get("event")
            if not isinstance(event, dict):
                continue
            if isinstance(event.get("stdout"), str):
                out.append(event["stdout"])
            ended = event.get("exit")
            if isinstance(ended, dict):
                if ended.get("error"):
                    raise AgentboxError("unknown", "the command could not be run in the box")
                exit_code = int(ended.get("exitCode") or 0)
        if exit_code is None:
            raise AgentboxError("unknown", "the command ended without an exit event")
        return exit_code, "".join(out)

    async def port_ticket(self, box_id: str, port: int) -> tuple[str, str]:
        """An address of a port of a box with a one-time ticket, and when the ticket expires.

        BoxService/CreateBoxTicket. The address is a bearer capability for a minute: it goes
        to the signed-in person and nowhere else (no log, no tool result, no error message).
        """
        answer = await self._rest(
            "POST",
            f"/v1/boxes/{quote(box_id, safe='')}:ticket",
            {"purpose": "BOX_TICKET_PURPOSE_PORT", "port": port},
        )
        return str(answer.get("url", "")), str(answer.get("expireTime", ""))

    async def start_browser(self, environment: str, name: str) -> str:
        """Start (or, by name, find again) a cloud browser; returns its id."""
        answer = await self._call("BrowserService", "StartBrowser", {"environment": environment, "name": name})
        browser_id = str((answer.get("browser") or {}).get("browserId", ""))
        if not browser_id:
            raise AgentboxError("unknown", "agentbox started a browser without an id")
        return browser_id

    async def connect_browser(self, browser_id: str) -> str:
        """The CDP address: agentbox's WebSocket proxy. It carries no credential."""
        answer = await self._call("BrowserService", "ConnectBrowser", {"browserId": browser_id})
        return str(answer.get("cdpUrl", ""))

    async def request_live_view(self, browser_id: str) -> str:
        """A link to the view page. It grants nothing without the user's own sign-in."""
        answer = await self._call("BrowserService", "RequestLiveView", {"browserId": browser_id})
        return str(answer.get("viewPageUrl", ""))
