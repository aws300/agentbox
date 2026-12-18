"""playground.v1.PlaygroundService: scenarios, the chat stream, artifacts, open boxes.

One turn, end to end (``chat``):

    1. who         the subject of the verified sign-in session (never a request field)
    2. where       the user's conversation, or a new one in the chosen scenario
    3. one at a time  a user runs one turn; a second is refused
    4. the token   the user's session token is exchanged for a delegated token for agentbox
                   (app/playground/delegation.py); from here on only that token is used
    5. the box     a scenario that works in a box gets it now: the one of the last turn if
                   agentbox still has it, else a new one (app/playground/boxes.py)
    6. the browser a scenario about the cloud browser starts it now and sends the watch link
    7. the agent   runs with agentbox attached and nothing local (app/playground/agent.py);
                   its events are streamed as they happen
    8. the end     `done`, also after an error. A caller that goes away cancels the turn.
                   The boxes stay open for the next turn; the CDP connection is dropped.

Closing what a conversation opened (README.md, "Lifecycle"):

    CloseBoxes          the user: "Close boxes", one box, "New conversation", another scenario
    CloseAllBoxes       the page, before it signs the user out
    the reaper          every minute: conversations that expired or made room for a newer
                        one, and cloud browsers nobody has used for a while
    begin_draining()    the server stops: everything, within a bounded time, started when
    and close()         the drain starts and finished after it

Watching the desktop of a custom-image box (``open_desktop``): the page asks, the stream is
started in the box, and the answer is the address of the stream with a one-time ticket of
agentbox. That address goes to the signed-in user in that answer and nowhere else: it is
never logged and never reaches the agent.

The first two run inside a request and act with the caller's delegated token. The last two
have no request: they use the user's cached delegated token while it is valid, else they
exchange the session token the user's last request carried (kept in memory for exactly this,
and dropped at sign-out). When neither works, agentbox's own idle timeout ends what is left.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import time
from collections.abc import AsyncGenerator, AsyncIterator
from urllib.parse import parse_qsl, urlencode, urlsplit, urlunsplit

import httpx
from connectrpc.code import Code
from connectrpc.request import RequestContext

from app.playground.agent import Agent, AgentSettings, ClaudeAgent, Turn
from app.playground.agentbox import AgentboxClient, AgentboxError
from app.playground.artifacts import ArtifactStore
from app.playground.boxes import CODE_INTERPRETER, CUSTOM_IMAGE, close, ensure_box, has_open, opened_in, refresh
from app.playground.browser import Connector, connect_with_playwright
from app.playground.conversations import Conversation, Conversations, RunningTurn, TurnInProgressError
from app.playground.delegation import DelegatedTokens, DelegationError, DelegationSettings, StaticToken, TokenSource
from app.playground.scenarios import SCENARIOS
from app.playground.tools import OwnTools
from app.server.identity import current_subject, current_token
from app.server.rpc import rpc_error
from infra.config import ConfigError, PlaygroundConfig
from infra.logging import get_logger, inject
from playground.v1 import playground_pb2

log = get_logger(__name__)

DOMAIN = "playground.v1"
_REAPER_INTERVAL_SECONDS = 60.0
# How long the shutdown waits for agentbox to close what is still open, counted from the
# start of the drain (the close runs beside it). The pre-stop wait and this must fit into
# the process's own bound (GRACEFUL_TIMEOUT) and the pod's termination grace period: what
# is cut off is left to agentbox's idle timeout.
SHUTDOWN_CLOSE_SECONDS = 8.0
# `Scenario.box` -> what kind of box that is.
_BOX_KINDS = {"code": CODE_INTERPRETER, "desktop": CUSTOM_IMAGE}


class PlaygroundService:
    def __init__(
        self,
        *,
        agent: Agent,
        tokens: TokenSource | None,
        conversations: Conversations,
        artifacts: ArtifactStore,
        agentbox_url: str,
        http: httpx.AsyncClient,
        browser_idle_seconds: float,
        box_environments: dict[str, str] | None = None,
    ) -> None:
        self._agent = agent
        self._tokens = tokens
        self._conversations = conversations
        self._artifacts = artifacts
        self._agentbox_url = agentbox_url
        self._http = http
        self._browser_idle_seconds = browser_idle_seconds
        # `Scenario.box` -> the name of that environment in agentbox.
        self._box_environments = box_environments or {"code": "code", "desktop": "desktop"}
        self._reaper: asyncio.Task[None] | None = None
        # The session token of each user's last request: what a close without a request
        # exchanges for a delegated token. Sent to the authorization server only.
        self._session_tokens: dict[str, str] = {}
        self._background: set[asyncio.Task[None]] = set()
        # The close that starts when the server drains, and the time by which it gives up.
        self._shutdown: asyncio.Task[None] | None = None
        self._shutdown_deadline: float | None = None

    async def list_scenarios(
        self,
        request: playground_pb2.ListScenariosRequest,
        ctx: RequestContext[playground_pb2.ListScenariosRequest, playground_pb2.ListScenariosResponse],
    ) -> playground_pb2.ListScenariosResponse:
        return playground_pb2.ListScenariosResponse(
            scenarios=[
                playground_pb2.Scenario(
                    scenario_id=scenario.scenario_id,
                    title=scenario.title,
                    component=scenario.component,
                    description=scenario.description,
                    starter_prompts=scenario.starter_prompts,
                )
                for scenario in SCENARIOS.values()
            ]
        )

    async def chat(
        self,
        request: playground_pb2.ChatRequest,
        ctx: RequestContext[playground_pb2.ChatRequest, playground_pb2.ChatResponse],
    ) -> AsyncIterator[playground_pb2.ChatResponse]:
        owner = current_subject()
        # Read now: the request's context does not outlive the first response message.
        user_token = current_token()
        tokens = self._tokens
        if tokens is None or not self._agentbox_url:
            raise rpc_error(
                Code.FAILED_PRECONDITION,
                "the playground is not configured to act for a signed-in user",
                reason="SIGN_IN_REQUIRED",
                domain=DOMAIN,
            )
        self._remember(owner, user_token)
        existing = self._find(owner, request)
        try:
            with self._conversations.turn(owner) as running:
                conversation = existing or self._conversations.start(owner, SCENARIOS[request.scenario_id])
                running.conversation_id = conversation.conversation_id
                if existing is None:
                    # A new conversation may have pushed out the user's oldest one.
                    self._close_retired_soon()
                inject(scenario=conversation.scenario.scenario_id, conversation=conversation.conversation_id)
                yield playground_pb2.ChatResponse(
                    started=playground_pb2.TurnStarted(
                        conversation_id=conversation.conversation_id, scenario_id=conversation.scenario.scenario_id
                    )
                )
                try:
                    turn = self._turn(tokens, owner, user_token, conversation, request.message, running)
                    # Closed here, so that a turn that is cut short ends the agent at once.
                    async with contextlib.aclosing(turn) as events:
                        async for event in events:
                            if running.stopped:
                                # The user's boxes were all closed (sign-out): there is no turn left.
                                break
                            yield event
                finally:
                    # The CDP connection was opened with this turn's token; the next turn reconnects.
                    await conversation.browser.disconnect()
                yield playground_pb2.ChatResponse(done=playground_pb2.TurnDone())
        except TurnInProgressError:
            raise rpc_error(
                Code.RESOURCE_EXHAUSTED,
                "another turn of yours is still running",
                reason="TURN_IN_PROGRESS",
                domain=DOMAIN,
            ) from None

    def _find(self, owner: str, request: playground_pb2.ChatRequest) -> Conversation | None:
        """The conversation the request continues; None for a first turn in a known scenario."""
        if request.conversation_id:
            conversation = self._conversations.get(owner, request.conversation_id)
            if conversation is None:
                raise _no_conversation()
            return conversation
        if request.scenario_id not in SCENARIOS:
            raise rpc_error(Code.NOT_FOUND, "no such scenario", reason="SCENARIO_NOT_FOUND", domain=DOMAIN)
        return None

    async def _turn(
        self,
        tokens: TokenSource,
        owner: str,
        user_token: str | None,
        conversation: Conversation,
        message: str,
        running: RunningTurn,
    ) -> AsyncGenerator[playground_pb2.ChatResponse]:
        self._start_reaper()
        try:
            token = await tokens.token_for(owner, user_token)
        except DelegationError as exc:
            # The error names the step and the server's error code, never a token.
            log.warning("playground.delegation_failed", step=exc.step, error=exc.error, status=exc.status)
            yield _error("DELEGATION_FAILED", "The playground could not get permission to act for you in agentbox.")
            return
        agentbox = AgentboxClient(self._http, self._agentbox_url, token)
        own = OwnTools(
            owner,
            conversation.conversation_id,
            agentbox,
            self._artifacts,
            conversation.browser,
            stopped=lambda: running.stopped,
        )
        box_id = ""
        # Under the conversation's lock: a close that is still running finishes first.
        async with conversation.lock:
            scenario = conversation.scenario
            if scenario.box:
                try:
                    gone, box = await ensure_box(
                        agentbox, conversation, self._box_environments[scenario.box], _BOX_KINDS[scenario.box]
                    )
                except AgentboxError as exc:
                    log.warning("playground.box_not_opened", code=exc.code)
                    if exc.code == "unauthenticated":
                        tokens.forget(owner)
                    yield _error("AGENTBOX_UNAVAILABLE", _BOX_FAILURES.get(exc.code, _BOX_FAILURE))
                    return
                if gone:
                    # agentbox ended the box of the last turn (its idle timeout); this is a new one.
                    yield playground_pb2.ChatResponse(box_closed=playground_pb2.BoxClosed(box_id=gone))
                yield playground_pb2.ChatResponse(box_opened=box.message())
                box_id = box.box_id
            if scenario.starts_browser:
                # The link to watch the browser is on the page before the agent opens anything.
                await own.start_browser()
                for produced in own.events:
                    yield produced
                own.events.clear()
        try:
            async for event in self._agent.run(Turn(conversation, message, agentbox, own, box_id)):
                if event.WhichOneof("event") == "error" and event.error.reason == "AGENTBOX_UNAVAILABLE":
                    tokens.forget(owner)
                yield event
        except Exception as exc:
            # An exception of the SDK can quote its command line; the type is enough.
            log.error("playground.turn_failed", error=type(exc).__name__)
            yield _error("AGENT_FAILED", "The agent stopped with an error. Try again.")

    async def get_artifact(
        self,
        request: playground_pb2.GetArtifactRequest,
        ctx: RequestContext[playground_pb2.GetArtifactRequest, playground_pb2.GetArtifactResponse],
    ) -> playground_pb2.GetArtifactResponse:
        artifact = self._artifacts.get(current_subject(), request.artifact_id)
        if artifact is None:
            # Also for an artifact of another user: it must look like one that does not exist.
            raise rpc_error(Code.NOT_FOUND, "no such artifact", reason="ARTIFACT_NOT_FOUND", domain=DOMAIN)
        return playground_pb2.GetArtifactResponse(
            artifact=playground_pb2.Artifact(
                artifact_id=artifact.artifact_id,
                name=artifact.name,
                media_type=artifact.media_type,
                size_bytes=len(artifact.data),
            ),
            data=artifact.data,
        )

    # ── what a conversation has open, and closing it ────────────────────────────

    async def list_open_boxes(
        self,
        request: playground_pb2.ListOpenBoxesRequest,
        ctx: RequestContext[playground_pb2.ListOpenBoxesRequest, playground_pb2.ListOpenBoxesResponse],
    ) -> playground_pb2.ListOpenBoxesResponse:
        owner, user_token = current_subject(), current_token()
        self._remember(owner, user_token)
        # A look, not a use: a page that keeps its list fresh does not keep the conversation alive.
        conversation = self._conversations.peek(owner, request.conversation_id)
        if conversation is None:
            raise _no_conversation()
        if not has_open(conversation):
            return playground_pb2.ListOpenBoxesResponse()
        agentbox = await self._agentbox_for(owner, user_token)
        async with conversation.lock:
            running = self._conversations.running(owner)
            if running is not None and running.conversation_id == conversation.conversation_id:
                # The turn is opening things right now; what it has is what the stream said.
                boxes = opened_in(conversation)
            else:
                try:
                    boxes = await refresh(agentbox, conversation)
                except AgentboxError as exc:
                    raise _agentbox_refused(exc) from None
        return playground_pb2.ListOpenBoxesResponse(boxes=[box.message() for box in boxes])

    async def close_boxes(
        self,
        request: playground_pb2.CloseBoxesRequest,
        ctx: RequestContext[playground_pb2.CloseBoxesRequest, playground_pb2.CloseBoxesResponse],
    ) -> playground_pb2.CloseBoxesResponse:
        owner, user_token = current_subject(), current_token()
        self._remember(owner, user_token)
        conversation = self._conversations.get(owner, request.conversation_id)
        if conversation is None:
            raise _no_conversation()
        running = self._conversations.running(owner)
        if running is not None and running.conversation_id == conversation.conversation_id:
            raise rpc_error(
                Code.FAILED_PRECONDITION,
                "the agent is still working in this conversation",
                reason="TURN_IN_PROGRESS",
                domain=DOMAIN,
            )
        if not has_open(conversation):
            return playground_pb2.CloseBoxesResponse()
        agentbox = await self._agentbox_for(owner, user_token)
        async with conversation.lock:
            closed, failed = await close(agentbox, conversation, set(request.box_ids) or None)
        return playground_pb2.CloseBoxesResponse(closed_box_ids=closed, failed_box_ids=failed)

    async def close_all_boxes(
        self,
        request: playground_pb2.CloseAllBoxesRequest,
        ctx: RequestContext[playground_pb2.CloseAllBoxesRequest, playground_pb2.CloseAllBoxesResponse],
    ) -> playground_pb2.CloseAllBoxesResponse:
        owner, user_token = current_subject(), current_token()
        running = self._conversations.running(owner)
        if running is not None:
            running.stopped = True
        closed: list[str] = []
        failed: list[str] = []
        try:
            mine = [conversation for conversation in self._conversations.of(owner) if has_open(conversation)]
            if mine:
                agentbox = await self._agentbox_for(owner, user_token)
                for done, left in await asyncio.gather(*(self._close(agentbox, c) for c in mine)):
                    closed += done
                    failed += left
        finally:
            # The user is leaving: nothing of theirs is kept to act with later.
            self._session_tokens.pop(owner, None)
            if self._tokens is not None:
                self._tokens.forget(owner)
        return playground_pb2.CloseAllBoxesResponse(closed_box_ids=closed, failed_box_ids=failed)

    async def open_desktop(
        self,
        request: playground_pb2.OpenDesktopRequest,
        ctx: RequestContext[playground_pb2.OpenDesktopRequest, playground_pb2.OpenDesktopResponse],
    ) -> playground_pb2.OpenDesktopResponse:
        """The address at which the caller watches the desktop of the conversation's box.

        The address carries a one-time ticket of agentbox. It is this call's answer and
        nothing else: not logged, not an event of the chat, never in front of the model.
        """
        owner, user_token = current_subject(), current_token()
        self._remember(owner, user_token)
        conversation = self._conversations.get(owner, request.conversation_id)
        if conversation is None:
            raise _no_conversation()
        box = conversation.box
        if conversation.scenario.box != "desktop" or not box.box_id:
            raise rpc_error(
                Code.FAILED_PRECONDITION,
                "this conversation has no open desktop box",
                reason="NO_DESKTOP",
                domain=DOMAIN,
            )
        agentbox = await self._agentbox_for(owner, user_token)
        try:
            # Safe to repeat: a stream that is running answers with the same port.
            exit_code, out = await agentbox.run_command(box.box_id, "sanddesk stream start", timeout_seconds=120)
            port = _stream_port(out) if exit_code == 0 else 0
            if not port:
                log.warning("playground.desktop_stream_not_started", exit_code=exit_code)
                raise rpc_error(
                    Code.UNAVAILABLE,
                    "the desktop's stream could not be started in the box",
                    reason="DESKTOP_UNAVAILABLE",
                    domain=DOMAIN,
                )
            url, expires = await agentbox.port_ticket(box.box_id, port)
        except AgentboxError as exc:
            if exc.code == "permission_denied":
                raise rpc_error(
                    Code.PERMISSION_DENIED,
                    "agentbox does not allow the playground to open a port of this box for you",
                    reason="DESKTOP_NOT_ALLOWED",
                    domain=DOMAIN,
                ) from None
            if exc.code in ("not_found", "failed_precondition"):
                raise rpc_error(
                    Code.FAILED_PRECONDITION,
                    "the desktop box of this conversation is not open any more",
                    reason="NO_DESKTOP",
                    domain=DOMAIN,
                ) from None
            raise _agentbox_refused(exc) from None
        page = _stream_page(url)
        if not page:
            raise rpc_error(
                Code.UNAVAILABLE,
                "agentbox has no address for the ports of a box",
                reason="DESKTOP_UNAVAILABLE",
                domain=DOMAIN,
            )
        answer = playground_pb2.OpenDesktopResponse(url=page)
        if expires:
            with contextlib.suppress(ValueError):
                answer.expire_time.FromJsonString(expires)
        return answer

    def _remember(self, owner: str, user_token: str | None) -> None:
        if user_token:
            self._session_tokens[owner] = user_token

    async def _agentbox_for(self, owner: str, user_token: str | None) -> AgentboxClient:
        """agentbox for the caller of a request: the delegated token of this user."""
        tokens = self._tokens
        if tokens is None or not self._agentbox_url:
            raise rpc_error(
                Code.FAILED_PRECONDITION,
                "the playground is not configured to act for a signed-in user",
                reason="SIGN_IN_REQUIRED",
                domain=DOMAIN,
            )
        try:
            token = await tokens.token_for(owner, user_token)
        except DelegationError as exc:
            log.warning("playground.delegation_failed", step=exc.step, error=exc.error, status=exc.status)
            raise rpc_error(
                Code.FAILED_PRECONDITION,
                "the playground could not get permission to act for you in agentbox",
                reason="DELEGATION_FAILED",
                domain=DOMAIN,
            ) from None
        return AgentboxClient(self._http, self._agentbox_url, token)

    async def _agentbox_without_request(self, owner: str) -> AgentboxClient | None:
        """agentbox for a user who is not there: the reaper and the shutdown.

        The cached delegated token while it is valid; else a new one, exchanged for the
        session token of the user's last request, if the authorization server still takes
        it. None when neither works: agentbox's idle timeout then ends what is open.
        """
        tokens = self._tokens
        if tokens is None or not self._agentbox_url:
            return None
        token = tokens.cached(owner)
        if token is None and owner in self._session_tokens:
            try:
                token = await tokens.token_for(owner, self._session_tokens[owner])
            except DelegationError as exc:
                log.info("playground.no_token_to_close", step=exc.step, error=exc.error)
                # It will not work the next time either.
                self._session_tokens.pop(owner, None)
        return AgentboxClient(self._http, self._agentbox_url, token) if token else None

    async def _close(
        self, agentbox: AgentboxClient, conversation: Conversation, only: set[str] | None = None
    ) -> tuple[list[str], list[str]]:
        async with conversation.lock:
            return await close(agentbox, conversation, only)

    async def _close_without_request(self, conversations: list[Conversation]) -> None:
        """Close what these conversations have open, for users who are not there."""
        for conversation in conversations:
            if not has_open(conversation):
                continue
            agentbox = await self._agentbox_without_request(conversation.owner)
            if agentbox is None:
                # No token to act with: agentbox ends them after its own idle timeout.
                log.info("playground.left_to_idle_timeout", open=len(opened_in(conversation)))
                await conversation.browser.disconnect()
                continue
            _, failed = await self._close(agentbox, conversation)
            if failed:
                log.warning("playground.left_to_idle_timeout", open=len(failed))

    def _close_retired_soon(self) -> None:
        retired = self._conversations.take_retired()
        if retired:
            task = asyncio.create_task(self._close_without_request(retired), name="playground-close-retired")
            self._background.add(task)
            task.add_done_callback(self._background.discard)

    # ── the reaper ──────────────────────────────────────────────────────────────

    def _start_reaper(self) -> None:
        if self._reaper is None or self._reaper.done():
            self._reaper = asyncio.create_task(self._reap_forever(), name="playground-reaper")

    async def _reap_forever(self) -> None:
        while True:
            await asyncio.sleep(_REAPER_INTERVAL_SECONDS)
            try:
                await self.reap()
            except Exception as exc:
                log.error("playground.reaper_failed", error=type(exc).__name__)

    async def reap(self) -> None:
        """Close what nobody uses any more: of conversations that are gone, and idle browsers."""
        await self._close_without_request(self._conversations.take_retired())
        await self.stop_idle_browsers(self._browser_idle_seconds)
        # A session token is kept only for a user who still has a conversation.
        for owner in [owner for owner in self._session_tokens if not self._conversations.of(owner)]:
            del self._session_tokens[owner]

    async def stop_idle_browsers(self, idle_seconds: float) -> None:
        """Stop the cloud browsers of conversations that have not used theirs for a while.

        The conversation and its box stay. A browser that cannot be stopped now (no token
        to act with) stays tracked and is tried again after another such while.
        """
        for conversation in self._conversations.idle_browsers(idle_seconds):
            agentbox = await self._agentbox_without_request(conversation.owner)
            browser = conversation.browser
            if agentbox is None:
                await browser.disconnect()
                browser.last_used = time.monotonic()
                continue
            _, failed = await self._close(agentbox, conversation, {browser.browser_id})
            if failed:
                browser.last_used = time.monotonic()

    def begin_draining(self) -> None:
        """The server began to drain: start closing everything now, beside the drain.

        The turns are being ended at this moment, so nothing is in use any more, and the
        time the listeners take to drain is not lost for the close.
        """
        if self._shutdown is None:
            self._shutdown = asyncio.create_task(self._close_everything(), name="playground-shutdown")

    async def _close_everything(self) -> None:
        """Close what every conversation has open, until the shutdown's deadline."""
        loop = asyncio.get_running_loop()
        if self._shutdown_deadline is None:
            self._shutdown_deadline = loop.time() + SHUTDOWN_CLOSE_SECONDS
        everything = [c for c in self._conversations.everything() if has_open(c)]
        self._conversations.take_retired()
        try:
            async with asyncio.timeout_at(self._shutdown_deadline):
                await asyncio.gather(*(self._close_without_request([c]) for c in everything))
        except TimeoutError:
            log.warning("playground.shutdown_close_timed_out", seconds=SHUTDOWN_CLOSE_SECONDS)

    async def close(self) -> None:
        """The server stops: close everything that is tracked, within a bounded time."""
        if self._reaper is not None:
            self._reaper.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await self._reaper
        for task in self._background:
            task.cancel()
        if self._shutdown is not None:
            await self._shutdown
        # Once more (or for the first time, when nothing drained): a turn that was ended by
        # the drain may have opened something after the first round looked.
        await self._close_everything()
        await self._http.aclose()


_BOX_FAILURE = "The box for this conversation could not be opened in agentbox. Try again in a moment."
_BOX_FAILURES = {
    "resource_exhausted": "You have as many boxes open in agentbox as you may have. Close some, then try again.",
    "permission_denied": "You are not allowed to use the box this conversation needs.",
    "not_found": "The environment this conversation's box is made from is not defined in agentbox.",
}


def _stream_port(out: str) -> int:
    """The port in what `sanddesk stream start` printed: one JSON object; 0 when it failed."""
    try:
        answer: object = json.loads(out.strip().splitlines()[-1])
    except (ValueError, IndexError):
        return 0
    if not isinstance(answer, dict) or "error" in answer:
        return 0
    port = answer.get("port")
    return port if isinstance(port, int) and 0 < port < 65536 else 0


def _stream_page(ticket_url: str) -> str:
    """The stream's page at a port address, keeping the ticket: E2B Desktop's address shape.

    View-only: in this demo the agent drives the desktop and the person watches.
    """
    parts = urlsplit(ticket_url)
    if parts.scheme != "https" or not parts.netloc:
        return ""
    query = [(name, value) for name, value in parse_qsl(parts.query, keep_blank_values=True) if name == "ticket"]
    query += [("autoconnect", "true"), ("resize", "scale"), ("view_only", "true")]
    return urlunsplit((parts.scheme, parts.netloc, "/vnc.html", urlencode(query), ""))


def _no_conversation() -> Exception:
    # Also for a conversation of another user: it must look like one that does not exist.
    return rpc_error(Code.NOT_FOUND, "no such conversation", reason="CONVERSATION_NOT_FOUND", domain=DOMAIN)


def _agentbox_refused(exc: AgentboxError) -> Exception:
    log.warning("playground.agentbox_refused", code=exc.code)
    return rpc_error(Code.UNAVAILABLE, "agentbox could not be asked", reason="AGENTBOX_UNAVAILABLE", domain=DOMAIN)


def _error(reason: str, message: str) -> playground_pb2.ChatResponse:
    return playground_pb2.ChatResponse(error=playground_pb2.TurnError(reason=reason, message=message))


def build_playground(
    config: PlaygroundConfig,
    issuer: str,
    *,
    agent: Agent | None = None,
    tokens: TokenSource | None = None,
    connect: Connector = connect_with_playwright,
    http: httpx.AsyncClient | None = None,
) -> PlaygroundService:
    """The service from the configuration. ``issuer`` is the sign-in issuer ("" in guest mode).

    ``agent``, ``tokens``, ``connect`` and ``http`` are replaced in tests.
    """
    http = http or httpx.AsyncClient(timeout=30.0)
    limits = config.limits
    return PlaygroundService(
        agent=agent
        or ClaudeAgent(
            AgentSettings(
                model=config.agent.model,
                aws_region=config.agent.awsRegion,
                max_turns=config.agent.maxTurns,
                turn_timeout_seconds=config.agent.turn_timeout_seconds,
                state_dir=config.agent.stateDir,
                toolset=config.scenarios.toolset,
                toolset_target=config.scenarios.toolsetTarget,
                managed_agent=config.scenarios.managedAgent,
            )
        ),
        tokens=tokens or token_source(config, issuer, http),
        conversations=Conversations(
            max_per_owner=limits.conversationsPerUser,
            ttl_seconds=limits.conversation_ttl_seconds,
            browser_environment=config.scenarios.browserEnvironment,
            connect=connect,
        ),
        artifacts=ArtifactStore(
            max_bytes=limits.artifactMaxBytes,
            max_bytes_per_owner=limits.artifactsPerUserBytes,
            ttl_seconds=limits.artifact_ttl_seconds,
        ),
        agentbox_url=config.agentbox.url,
        http=http,
        browser_idle_seconds=limits.browser_idle_seconds,
        box_environments={"code": config.scenarios.codeEnvironment, "desktop": config.scenarios.desktopEnvironment},
    )


def token_source(config: PlaygroundConfig, issuer: str, http: httpx.AsyncClient) -> TokenSource | None:
    """How the playground gets a token for agentbox; None when it cannot (Chat then refuses)."""
    if config.agentbox_token:
        log.warning("playground.static_token", note="every caller acts as the identity of PLAYGROUND_AGENTBOX_TOKEN")
        return StaticToken(config.agentbox_token)
    delegation = config.delegation
    if not delegation.agentId and not config.agent_secret:
        return None
    if not delegation.agentId or not config.agent_secret:
        raise ConfigError("playground.delegation.agentId and PLAYGROUND_AGENT_SECRET must be set together")
    issuer = (delegation.issuer or issuer).rstrip("/")
    if not issuer or not config.agentbox.url:
        raise ConfigError("the delegation needs dependencies.auth (or playground.delegation.issuer) and agentbox.url")
    settings = DelegationSettings(
        delegation_endpoint=delegation.delegationEndpoint or f"{issuer}/auth/v1/user/delegations",
        token_endpoint=delegation.tokenEndpoint or f"{issuer}/auth/v1/token",
        agent_id=delegation.agentId,
        agent_secret=config.agent_secret,
        resource=config.agentbox.resource,
        scopes=tuple(config.agentbox.scopes.split()),
        ttl_seconds=delegation.token_ttl_seconds,
    )
    # A cached token is reused only while it outlasts a whole turn.
    return DelegatedTokens(http, settings, min_remaining=config.agent.turn_timeout_seconds + 30)
