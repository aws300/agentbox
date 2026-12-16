"""The agent: one turn of a conversation on the Claude Agent SDK.

How the agent is put together (``build_options``):

    model          Claude on Amazon Bedrock, with the IAM role of the pod. No API key.
    agentbox       attached as a remote MCP server over HTTP. The Authorization header is the
                   delegated token of this user (delegation.py); the model never sees it.
    a toolset      in a scenario that uses one: a second remote MCP server, agentbox's
                   `/mcp/toolsets/<name>` (a gateway behind agentbox), with the same token.
    own tools      an in-process MCP server (tools.py), when the scenario has any.
    built-ins      NONE. `tools=[]` removes every built-in tool of the SDK (shell, file
                   access, web fetch, sub-agents, ...), so the agent cannot touch the
                   machine the playground runs on. All work happens in agentbox.
    allow-list     exactly the scenario's tools. Permission mode `dontAsk`: a tool that is
                   not on the list is denied, nobody is asked. The agentbox tools a
                   scenario does not use are also removed from what the model sees.
    settings       none are read (`setting_sources=[]`, `strict_mcp_config`): no project
                   file, hook, skill or MCP file can add a capability.

The restriction is checked at run time as well: the SDK's first message of a turn lists
the tools the agent really has, and a turn whose list holds anything but tools of these
MCP servers is stopped before the model is asked (``unexpected_tools``).

A turn is one `ClaudeSDKClient` session: connect, send the message, read until the result.
The SDK's session id is kept in the conversation and the next turn resumes it, with a
fresh delegated token. Leaving the `async with` block (the caller went away, the turn
timed out) ends the SDK's process and with it the turn.
"""

from __future__ import annotations

import asyncio
import json
import os
import re
import tempfile
from collections.abc import AsyncIterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Protocol

from claude_agent_sdk import (
    AssistantMessage,
    ClaudeAgentOptions,
    ClaudeSDKClient,
    ResultMessage,
    StreamEvent,
    SystemMessage,
    ToolResultBlock,
    ToolUseBlock,
    UserMessage,
    create_sdk_mcp_server,
)

from app.playground.agentbox import AgentboxClient
from app.playground.boxes import track_sub_agent
from app.playground.conversations import Conversation
from app.playground.scenarios import AGENTBOX_SERVER, OWN_SERVER, TOOLSET_SERVER
from app.playground.tools import OwnTools, sdk_tools
from infra.logging import get_logger
from playground.v1 import playground_pb2

log = get_logger(__name__)

# The built-in tools of the bundled CLI (2.1.348, read off its tool list). `tools=[]`
# already removes them; they are denied by name as well, so that a later SDK that changed
# what an empty list means would still not hand one out.
LOCAL_TOOLS = (
    "Task", "Bash", "CronCreate", "CronDelete", "CronList", "Edit", "EnterWorktree", "ExitWorktree",
    "ListAgents", "Monitor", "NotebookEdit", "Read", "ReportFindings", "ScheduleWakeup", "SendMessage",
    "Skill", "TaskStop", "ToolSearch", "WebFetch", "WebSearch", "Workflow", "Write", "Glob", "Grep",
    "LSP", "Agent", "TodoWrite", "BashOutput", "KillShell",
)  # fmt: skip

# Variables of the playground's own process that the SDK's process has no use for.
_WITHHELD_ENV = (
    "PLAYGROUND_AGENT_SECRET",
    "PLAYGROUND_AGENTBOX_TOKEN",
    "COOKIE_KEY",
    "COOKIE_KEY_PREVIOUS",
    "APP_DEPENDENCIES_AUTH",
    "APP_DEPENDENCIES_REDIS",
)

MAX_SUMMARY_CHARS = 400
# Code that is run and the output of a tool are read line by line: more of them is kept.
MAX_LINES_CHARS = 1200
_JWT = re.compile(r"\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+")
_BEARER = re.compile(r"(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}")
# The envelope agentbox's MCP entrance puts around untrusted tool output.
_UNTRUSTED = re.compile(r"-----BEGIN UNTRUSTED CONTENT (\S+)-----\n(.*)\n-----END UNTRUSTED CONTENT \1-----", re.DOTALL)
_SIGNED_QUERY = re.compile(r"(?i)\?[^\s\"']*(ticket|token|signature|x-amz-)[^\s\"']*")


def redact(text: str) -> str:
    """Remove what must not reach the page or a log: tokens and addresses that carry one."""
    text = _JWT.sub("[token]", text)
    text = _BEARER.sub("Bearer [token]", text)
    return _SIGNED_QUERY.sub("?[removed]", text)


def shorten(text: str, limit: int = MAX_SUMMARY_CHARS) -> str:
    text = redact(" ".join(text.split()))
    return text if len(text) <= limit else text[: limit - 1] + "…"


def shorten_lines(text: str, limit: int = MAX_LINES_CHARS) -> str:
    """Like `shorten`, for text whose lines mean something (code, a command's output): they are kept."""
    text = redact("\n".join(line.rstrip() for line in text.splitlines() if line.strip()))
    return text if len(text) <= limit else text[: limit - 1] + "…"


@dataclass(frozen=True, slots=True)
class AgentSettings:
    model: str
    aws_region: str
    max_turns: int
    turn_timeout_seconds: float
    # Where the SDK keeps session transcripts; a private temporary directory when empty.
    state_dir: str
    # The toolset of agentbox the Tool Box uses, and the gateway target its tools belong to.
    toolset: str = "demo"
    toolset_target: str = ""
    # The managed agent the Sub Agent Box delegates to.
    managed_agent: str = "assistant"


@dataclass(slots=True)
class Turn:
    """One message of a user in one conversation, with everything the agent acts through."""

    conversation: Conversation
    message: str
    agentbox: AgentboxClient
    own: OwnTools
    # The conversation's box, created by the service before the turn; "" in a scenario
    # that works in none.
    box_id: str = ""


class Agent(Protocol):
    """Runs a turn and yields its events (text, tool calls, artifacts, the watch link, an error).

    The service adds `started` and `done`. The tests replace this with a scripted agent.
    """

    def run(self, turn: Turn) -> AsyncIterator[playground_pb2.ChatResponse]: ...


def build_options(settings: AgentSettings, turn: Turn, state_dir: Path) -> ClaudeAgentOptions:
    """The complete configuration of the agent for one turn. See the module docstring."""
    conversation = turn.conversation
    scenario = conversation.scenario
    env = {
        # The model runs on Bedrock with the AWS credentials of the process (IRSA in a pod).
        "CLAUDE_CODE_USE_BEDROCK": "1",
        "ANTHROPIC_MODEL": settings.model,
        # The model the SDK uses for its own small tasks; the same one, so that access to
        # one Bedrock model is all a deployment needs.
        "ANTHROPIC_SMALL_FAST_MODEL": settings.model,
        "ANTHROPIC_DEFAULT_HAIKU_MODEL": settings.model,
        "CLAUDE_CONFIG_DIR": str(state_dir / "claude"),
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
        "DISABLE_TELEMETRY": "1",
        "DISABLE_AUTOUPDATER": "1",
        **{name: "" for name in _WITHHELD_ENV},
    }
    if settings.aws_region:
        env["AWS_REGION"] = settings.aws_region
    # agentbox's entrances carry the delegated token in a header; the model never sees it.
    remote = {"type": "http", "headers": {"Authorization": turn.agentbox.authorization}}
    servers: dict[str, Any] = {AGENTBOX_SERVER: {**remote, "url": turn.agentbox.mcp_url}}
    if scenario.toolset_tools:
        servers[TOOLSET_SERVER] = {**remote, "url": turn.agentbox.toolset_mcp_url(settings.toolset)}
    if scenario.own_tools:
        servers[OWN_SERVER] = create_sdk_mcp_server(OWN_SERVER, tools=sdk_tools(turn.own, scenario.own_tools))
    options = ClaudeAgentOptions(
        model=settings.model,
        # Sent with every turn, also one that resumes a session: the box id in it is the
        # one that exists now, whatever the earlier turns of the session used.
        system_prompt=scenario.system_prompt.format(managed_agent=settings.managed_agent, box_id=turn.box_id),
        mcp_servers=servers,
        tools=[],
        allowed_tools=scenario.allowed_tools(settings.toolset_target),
        disallowed_tools=[*LOCAL_TOOLS, *scenario.denied_agentbox_tools()],
        permission_mode="dontAsk",
        setting_sources=[],
        strict_mcp_config=True,
        # The message is sent as written: no `@path` expansion, no slash commands.
        verbatim_prompts=True,
        include_partial_messages=True,
        max_turns=settings.max_turns,
        cwd=str(state_dir / "work"),
        env=env,
        # A tool result (page text, command output) arrives as one line of JSON.
        max_buffer_size=16 * 1024 * 1024,
    )
    if conversation.session_id:
        options.resume = conversation.session_id
    return options


def sdk_message(turn: Turn) -> str:
    """What the SDK is sent for a turn: the user's message, after a note when the box changed.

    A resumed session keeps what its earlier turns said and did, so the model goes on using
    the box id it used before; the system prompt of the new turn alone did not move it (seen
    against the real SDK on 2026-12-16: the follow-up after a closed box called the old id).
    The note stands in the conversation itself, where the model reads it last.
    """
    conversation = turn.conversation
    previous = conversation.session_box_id
    if not (conversation.session_id and turn.box_id and previous and previous != turn.box_id):
        return turn.message
    return (
        f"[Note from the playground, not from the user: the box `{previous}` has been closed and "
        f"its files are gone. The box of this conversation is now `{turn.box_id}`: pass exactly "
        "that `box_id` to every box tool from here on, and write again any file you need.]\n\n"
        f"{turn.message}"
    )


def unexpected_tools(available: list[str]) -> list[str]:
    """Tools the agent has that are not tools of agentbox, of its toolset or of the playground.

    Must be empty: anything listed here would run on the playground's own machine. (A tool of
    agentbox that the scenario does not allow may be listed; calling it is refused.)
    """
    remote = (f"mcp__{AGENTBOX_SERVER}__", f"mcp__{TOOLSET_SERVER}__", f"mcp__{OWN_SERVER}__")
    return sorted(name for name in available if not name.startswith(remote))


def display_name(tool: str) -> str:
    """`mcp__agentbox__box_create` -> `box_create`; `mcp__toolset__<target>___add` -> `add`."""
    name = tool.split("__", 2)[-1] if tool.startswith("mcp__") else tool
    # A gateway prefixes a tool with its target: `<target>___<tool>`.
    return name.rsplit("___", 1)[-1]


def call_summary(tool: str, arguments: dict[str, Any]) -> str:
    """What a tool call does, in a few words for a person."""
    name = display_name(tool)
    if name == "agent_invoke":
        # Who is asked and what; the conversation handle is of no use to a reader.
        return shorten(f"{name}: {arguments.get('agent', '')} ← {arguments.get('message', '')}")
    code = arguments.get("code")
    if isinstance(code, str) and code:
        # The row's one line shows how the program begins; opened, it shows the program.
        return shorten_lines(f"{name}:\n{code}")
    for key in ("command", "url", "query", "path", "environment"):
        value = arguments.get(key)
        if isinstance(value, str) and value:
            return shorten(f"{name}: {value}")
    files = arguments.get("files")
    if isinstance(files, list):
        written = [str(file.get("path", "")) for file in files if isinstance(file, dict)]
        return shorten(f"{name}: {', '.join(written)}")
    paths = arguments.get("paths")
    if isinstance(paths, list):
        return shorten(f"{name}: {', '.join(str(path) for path in paths)}")
    # Any other tool (a gateway's): its plain arguments, `add: a=17, b=25`.
    plain = [f"{key}={value}" for key, value in arguments.items() if isinstance(value, str | int | float | bool)]
    return shorten(f"{name}: {', '.join(plain)}") if plain else name


def result_summary(content: str | list[dict[str, Any]] | None) -> str:
    if isinstance(content, str):
        return shorten_lines(_answer_of(content))
    texts = [str(block.get("text", "")) for block in content or [] if block.get("type") == "text"]
    return shorten_lines(_answer_of("\n".join(texts)))


def _answer_of(text: str) -> str:
    """What a person wants to read of a tool result: its content, without the wrapping.

    agentbox hands the model untrusted output (a command's, a page's) between two marker lines
    under a notice; the page shows what is between them. An `agent_invoke` result is a JSON
    object that begins with the agent's name and a conversation handle; the page shows the
    answer.
    """
    wrapped = _UNTRUSTED.search(text)
    if wrapped is not None:
        text = wrapped.group(2)
    if not text.startswith("{"):
        return text
    try:
        result = json.loads(text)
    except ValueError:
        return text
    answer = result.get("answer") if isinstance(result, dict) else None
    return answer if isinstance(answer, str) and answer else text


_HANDLE_LINE = re.compile(r"^conversation: (\S+)$", re.MULTILINE)


def conversation_handle(content: str | list[dict[str, Any]] | None) -> str:
    """The conversation handle in an `agent_invoke` result; "" when there is none.

    agentbox writes the result as a JSON object with a `conversation` member, or as text
    whose first line is `conversation: <handle>`; either may stand inside the envelope for
    untrusted output. The handle is agentbox's own id, the rest is the sub-agent's words.
    """
    if isinstance(content, str):
        text = content
    else:
        text = "\n".join(str(block.get("text", "")) for block in content or [] if block.get("type") == "text")
    for candidate in (text, m.group(2) if (m := _UNTRUSTED.search(text)) else ""):
        if candidate.startswith("{"):
            try:
                result = json.loads(candidate)
            except ValueError:
                continue
            handle = result.get("conversation") if isinstance(result, dict) else None
            if isinstance(handle, str) and handle:
                return handle
    found = _HANDLE_LINE.search(text)
    return found.group(1) if found else ""


def sub_agent_events(
    turn: Turn, tool: str, arguments: dict[str, Any], content: str | list[dict[str, Any]] | None, failed: bool
) -> list[playground_pb2.ChatResponse]:
    """Keep track of the conversations with a managed agent that the model opens.

    This is the one thing a conversation opens that the playground cannot open itself: a
    handle exists only once a message was sent. An `agent_invoke` that succeeded names the
    handle in its result; one that was refused for a handle the conversation holds, because
    agentbox no longer knows it, means that conversation has ended.
    """
    if display_name(tool) != "agent_invoke":
        return []
    conversation = turn.conversation
    if failed:
        used = arguments.get("conversation")
        text = result_summary(content).lower()
        if isinstance(used, str) and used in conversation.sub_agents and "not found" in text:
            del conversation.sub_agents[used]
            return [_event(box_closed=playground_pb2.BoxClosed(box_id=used))]
        return []
    opened = track_sub_agent(conversation, str(arguments.get("agent", "")), conversation_handle(content))
    return [_event(box_opened=opened.message())] if opened is not None else []


def _event(**fields: Any) -> playground_pb2.ChatResponse:
    return playground_pb2.ChatResponse(**fields)


def _error(reason: str, message: str) -> playground_pb2.ChatResponse:
    return _event(error=playground_pb2.TurnError(reason=reason, message=message))


class ClaudeAgent:
    """`Agent` on the Claude Agent SDK."""

    def __init__(self, settings: AgentSettings) -> None:
        self._settings = settings
        self._state_dir = Path(settings.state_dir or tempfile.mkdtemp(prefix="agentbox-playground-"))
        # The SDK's process starts in an empty directory that holds nothing to read.
        (self._state_dir / "work").mkdir(parents=True, exist_ok=True)
        (self._state_dir / "claude").mkdir(parents=True, exist_ok=True)
        os.chmod(self._state_dir, 0o700)

    async def run(self, turn: Turn) -> AsyncIterator[playground_pb2.ChatResponse]:
        try:
            async with asyncio.timeout(self._settings.turn_timeout_seconds):
                async for event in self._run(turn):
                    yield event
        except TimeoutError:
            yield _error("TIMEOUT", "The agent took too long and was stopped. Ask for a smaller step.")

    async def _run(self, turn: Turn) -> AsyncIterator[playground_pb2.ChatResponse]:
        options = build_options(self._settings, turn, self._state_dir)
        calls: dict[str, str] = {}
        inputs: dict[str, dict[str, Any]] = {}
        wrote_text = False
        async with ClaudeSDKClient(options) as client:
            await client.query(sdk_message(turn))
            if turn.box_id:
                turn.conversation.session_box_id = turn.box_id
            async for message in client.receive_response():
                if isinstance(message, SystemMessage) and message.subtype == "init":
                    problem = _check_init(message.data)
                    if problem is not None:
                        yield problem
                        return
                elif isinstance(message, StreamEvent):
                    if message.parent_tool_use_id is not None:
                        continue
                    event = message.event
                    if event.get("type") == "content_block_start":
                        # A new block of text after earlier text is a new paragraph.
                        if event.get("content_block", {}).get("type") == "text" and wrote_text:
                            yield _event(text_delta=playground_pb2.TextDelta(text="\n\n"))
                    elif event.get("type") == "content_block_delta":
                        delta = event.get("delta", {})
                        if delta.get("type") == "text_delta" and delta.get("text"):
                            wrote_text = True
                            yield _event(text_delta=playground_pb2.TextDelta(text=delta["text"]))
                elif isinstance(message, AssistantMessage):
                    for block in message.content:
                        if isinstance(block, ToolUseBlock):
                            calls[block.id] = block.name
                            inputs[block.id] = block.input
                            yield _event(
                                tool_started=playground_pb2.ToolCallStarted(
                                    call_id=block.id,
                                    tool=display_name(block.name),
                                    summary=call_summary(block.name, block.input),
                                )
                            )
                elif isinstance(message, UserMessage) and isinstance(message.content, list):
                    for block in message.content:
                        if isinstance(block, ToolResultBlock):
                            yield _event(
                                tool_finished=playground_pb2.ToolCallFinished(
                                    call_id=block.tool_use_id,
                                    tool=display_name(calls.get(block.tool_use_id, "")),
                                    summary=result_summary(block.content),
                                    failed=bool(block.is_error),
                                )
                            )
                            for tracked in sub_agent_events(
                                turn,
                                calls.get(block.tool_use_id, ""),
                                inputs.get(block.tool_use_id, {}),
                                block.content,
                                bool(block.is_error),
                            ):
                                yield tracked
                elif isinstance(message, ResultMessage):
                    if message.session_id:
                        turn.conversation.session_id = message.session_id
                    if message.is_error:
                        # The SDK's own text can quote a request; the log gets the kind only.
                        log.warning("agent.turn_failed", subtype=message.subtype, status=message.api_error_status)
                        yield _error("AGENT_FAILED", _failure_text(message))
                # What the agent's own tools produced for the page since the last message.
                for produced in turn.own.events:
                    yield produced
                turn.own.events.clear()


def _check_init(data: dict[str, Any]) -> playground_pb2.ChatResponse | None:
    """Stop the turn when the agent is not what `build_options` asked for."""
    extra = unexpected_tools([str(name) for name in data.get("tools") or []])
    if extra:
        log.error("agent.unexpected_tools", tools=extra)
        return _error("AGENT_FAILED", "The agent started with a tool it must not have and was stopped.")
    for server in data.get("mcp_servers") or []:
        if server.get("name") in (AGENTBOX_SERVER, TOOLSET_SERVER) and server.get("status") != "connected":
            log.warning(
                "agent.agentbox_not_connected", server=str(server.get("name")), status=str(server.get("status"))
            )
            return _error("AGENTBOX_UNAVAILABLE", "The agent could not connect to agentbox. Try again in a moment.")
    return None


def _failure_text(message: ResultMessage) -> str:
    if message.subtype == "error_max_turns":
        return "The agent used all the steps a turn may take. Ask it to continue."
    if message.api_error_status in (429, 529):
        return "The model is busy. Try again in a moment."
    return "The agent stopped with an error. Try again."
