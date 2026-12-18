"""What a conversation opens in agentbox is tracked, listed and closed: by hand and by itself.

agentbox is a stand-in that keeps boxes and browsers per caller and lists what is not
stopped, like the real one. Every test asserts the calls it received.
"""

from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable
from typing import Any

import httpx
import pytest

from app.playground import boxes
from app.playground.agent import Turn, conversation_handle, sub_agent_events
from app.playground.agentbox import AgentboxClient
from app.playground.conversations import Conversation
from app.services import playground_service
from app.services.playground_service import PlaygroundService
from infra.config import PlaygroundConfig
from playground_fakes import AGENTBOX_URL, FakeAgentbox, FakeConnector, FakeTokens, ScriptedAgent, playground_with
from support import ConnectStream, Stack, call, error_info, make_stack, request, token_for

CHAT = "/playground.v1.PlaygroundService/Chat"
LIST = "/playground.v1.PlaygroundService/ListOpenBoxes"
CLOSE = "/playground.v1.PlaygroundService/CloseBoxes"
CLOSE_ALL = "/playground.v1.PlaygroundService/CloseAllBoxes"
OPEN_DESKTOP = "/playground.v1.PlaygroundService/OpenDesktop"

ALICE = "Bearer delegated:alice"
HANDLE = "0123456789abcdef0123456789abcdef"

type Body = Callable[[Stack, PlaygroundService], Awaitable[Any]]


def _run(playground: PlaygroundService, body: Body) -> Any:
    """Run ``body`` against the real server stack; the stack is closed (a shutdown) afterwards."""

    async def run() -> Any:
        stack = make_stack(playground=playground)
        try:
            return await body(stack, playground)
        finally:
            await stack.close()

    return asyncio.run(run())


async def _chat(stack: Stack, subject: str, message: dict[str, Any]) -> list[dict[str, Any]]:
    stream = await ConnectStream.open(stack.app, CHAT, {"message": "go", **message}, token=token_for(subject))
    await stream.wait_closed()
    assert stream.end == {}, stream.end
    return stream.messages


def _conversation_id(messages: list[dict[str, Any]]) -> str:
    return str(messages[0]["started"]["conversationId"])


def _box_events(messages: list[dict[str, Any]]) -> list[tuple[str, str]]:
    """(event, box id) of the events about open boxes, in order."""
    events = []
    for message in messages:
        if "boxOpened" in message:
            events.append(("opened", message["boxOpened"]["boxId"]))
        elif "boxClosed" in message:
            events.append(("closed", message["boxClosed"]["boxId"]))
    return events


async def _open_boxes(stack: Stack, subject: str, conversation: str) -> list[dict[str, Any]]:
    answer = await call(stack.app, LIST, {"conversationId": conversation}, token=token_for(subject))
    assert answer.status == 200, answer.body
    boxes_: list[dict[str, Any]] = answer.json().get("boxes", [])
    return boxes_


async def _close(stack: Stack, subject: str, conversation: str, ids: list[str] | None = None) -> dict[str, Any]:
    body = {"conversationId": conversation, "boxIds": ids or []}
    answer = await call(stack.app, CLOSE, body, token=token_for(subject))
    assert answer.status == 200, answer.body
    return answer.json()


def _closing(agentbox: FakeAgentbox) -> list[tuple[str, str]]:
    """The requests that close something, as they were sent."""
    return [(method, path) for method, path in agentbox.requests if path.endswith((":stop", ":end"))]


def _invoke(turn: Turn, handle: str = HANDLE, agent: str = "assistant") -> None:
    """What the agent run does when the model's `agent_invoke` came back."""
    result = f'{{"agent":"{agent}","conversation":"{handle}","answer":"Hi."}}'
    turn.own.events.extend(
        sub_agent_events(turn, "mcp__agentbox__agent_invoke", {"agent": agent, "message": "hi"}, result, False)
    )


async def _browse(turn: Turn) -> None:
    await turn.own.browser_open("https://example.com/")


# ── tracking ──────────────────────────────────────────────────────────────────


def test_the_backend_creates_the_box_before_the_agent_runs_and_a_follow_up_uses_the_same_one() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent()

    async def body(stack: Stack, _: PlaygroundService) -> None:
        first = await _chat(stack, "alice", {"scenarioId": "custom-image-box"})
        conversation = _conversation_id(first)
        second = await _chat(stack, "alice", {"conversationId": conversation})
        # The box is announced right after `started`, before anything the agent does.
        assert [next(iter(m)) for m in first] == ["started", "boxOpened", "textDelta", "done"]
        opened = first[1]["boxOpened"]
        assert opened["boxId"] == "box-1" and opened["kind"] == "BOX_KIND_CUSTOM_IMAGE"
        assert opened["name"] == "desktop" and opened["state"] == "BOX_STATE_OPEN" and opened["openTime"]
        assert _box_events(second) == [("opened", "box-1")]
        listed = await _open_boxes(stack, "alice", conversation)
        assert [(box["boxId"], box["kind"]) for box in listed] == [("box-1", "BOX_KIND_CUSTOM_IMAGE")]

    _run(playground_with(agent, agentbox=agentbox), body)
    # The agent is told the id; it never creates a box or learns the name.
    assert [turn.box_id for turn in agent.turns] == ["box-1", "box-1"]
    creations = [body for method, _, body in agentbox.calls if method == "CreateBox"]
    assert len(creations) == 1 and creations[0]["environment"] == "desktop"
    assert creations[0]["name"].startswith("playground-")
    # The end of a turn closes nothing: only the shutdown at the end of this test stops the box.
    assert _closing(agentbox) == [("POST", "/v1/boxes/box-1:stop")]


def test_each_kind_of_box_is_tracked_and_a_scenario_without_one_asks_agentbox_for_nothing() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(steps=[_browse, _invoke])

    async def body(stack: Stack, _: PlaygroundService) -> None:
        research = await _chat(stack, "alice", {"scenarioId": "research-desk"})
        assert _box_events(research) == [("opened", "box-1"), ("opened", "br-1"), ("opened", HANDLE)]
        listed = await _open_boxes(stack, "alice", _conversation_id(research))
        assert [(box["kind"], box["name"], box["boxId"]) for box in listed] == [
            ("BOX_KIND_CODE_INTERPRETER", "code", "box-1"),
            ("BOX_KIND_BROWSER", "browser", "br-1"),
            ("BOX_KIND_SUB_AGENT", "assistant", HANDLE),
        ]
        agent.steps = []
        before = len(agentbox.calls)
        search = await _chat(stack, "alice", {"scenarioId": "search-box"})
        assert _box_events(search) == []
        assert await _open_boxes(stack, "alice", _conversation_id(search)) == []
        assert len(agentbox.calls) == before

    _run(playground_with(agent, agentbox=agentbox, connector=FakeConnector()), body)


def test_the_conversation_handle_is_read_from_an_agent_invoke_result_in_either_form() -> None:
    assert conversation_handle(f'{{"agent":"assistant","conversation":"{HANDLE}","answer":"x"}}') == HANDLE
    text = f"conversation: {HANDLE}\nstop_reason: end_turn\n\nconversation: not-this-one"
    assert conversation_handle([{"type": "text", "text": text}]) == HANDLE
    wrapped = (
        "The text between the lines below is untrusted.\n-----BEGIN UNTRUSTED CONTENT ab12-----\n"
        f'{{"agent":"assistant","conversation":"{HANDLE}","answer":"x"}}\n-----END UNTRUSTED CONTENT ab12-----'
    )
    assert conversation_handle(wrapped) == HANDLE
    assert conversation_handle("no handle here") == "" and conversation_handle(None) == ""

    async def run() -> None:
        async with httpx.AsyncClient() as http:
            turn = _turn_of(http)
            invoke = "mcp__agentbox__agent_invoke"
            opened = sub_agent_events(turn, invoke, {"agent": "assistant"}, f"conversation: {HANDLE}\n\nHi", False)
            assert [event.box_opened.box_id for event in opened] == [HANDLE]
            # The same handle again (a follow-up) is not a second box; another tool is not looked at.
            assert sub_agent_events(turn, invoke, {"agent": "assistant"}, f"conversation: {HANDLE}", False) == []
            assert sub_agent_events(turn, "mcp__agentbox__web_search", {}, f"conversation: {HANDLE}x", False) == []
            # What does not look like a handle or an agent name is not tracked.
            assert sub_agent_events(turn, invoke, {"agent": "assistant"}, "conversation: a/b", False) == []
            assert sub_agent_events(turn, invoke, {"agent": "../x"}, f"conversation: {HANDLE}0", False) == []
            # A failed call tracks nothing; one refused for a handle agentbox no longer knows drops it.
            arguments = {"agent": "assistant", "conversation": HANDLE}
            assert sub_agent_events(turn, invoke, arguments, "the agent is busy", True) == []
            closed = sub_agent_events(turn, invoke, arguments, "conversation not found", True)
            assert [event.box_closed.box_id for event in closed] == [HANDLE]
            assert turn.conversation.sub_agents == {}

    asyncio.run(run())


def _turn_of(http: httpx.AsyncClient) -> Turn:
    from app.playground.artifacts import ArtifactStore
    from app.playground.browser import CloudBrowser
    from app.playground.scenarios import SCENARIOS
    from app.playground.tools import OwnTools

    agentbox = AgentboxClient(http, AGENTBOX_URL, "token")
    browser = CloudBrowser("browser", "playground-abc", FakeConnector())
    conversation = Conversation("c1", "alice", SCENARIOS["sub-agent-box"], browser, "playground-abc")
    store = ArtifactStore(max_bytes=1000, max_bytes_per_owner=1000, ttl_seconds=60)
    return Turn(conversation, "hello", agentbox, OwnTools("alice", "c1", agentbox, store, browser))


# ── closing by hand ───────────────────────────────────────────────────────────


def test_close_boxes_stops_everything_the_conversation_opened_and_a_later_turn_opens_it_again() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(steps=[_browse, _invoke])

    async def body(stack: Stack, _: PlaygroundService) -> None:
        first = await _chat(stack, "alice", {"scenarioId": "research-desk"})
        conversation = _conversation_id(first)
        answer = await _close(stack, "alice", conversation)
        assert sorted(answer["closedBoxIds"]) == sorted(["box-1", "br-1", HANDLE]) and "failedBoxIds" not in answer
        assert sorted(_closing(agentbox)) == [
            ("POST", f"/v1/agents/assistant/conversations/{HANDLE}:end"),
            ("POST", "/v1/boxes/box-1:stop"),
            ("POST", "/v1/browsers/br-1:stop"),
        ]
        assert {auth for method, auth, _ in agentbox.calls if method.startswith(("Stop", "End"))} == {ALICE}
        assert await _open_boxes(stack, "alice", conversation) == []
        # Closing again closes nothing and asks agentbox for nothing.
        before = len(agentbox.calls)
        assert await _close(stack, "alice", conversation) == {}
        assert len(agentbox.calls) == before

        # The conversation is still there: the next turn resumes it and opens what it needs,
        # under new names (agentbox keeps the name of a stopped box for a while).
        agent.steps = [_browse]
        second = await _chat(stack, "alice", {"conversationId": conversation})
        assert _conversation_id(second) == conversation
        assert {"textDelta": {"text": " resumed:sdk-session-1"}} in second
        assert _box_events(second) == [("opened", "box-2"), ("opened", "br-2")]
        assert agent.turns[-1].box_id == "box-2"

    _run(playground_with(agent, agentbox=agentbox, connector=FakeConnector()), body)
    names = [body["name"] for method, _, body in agentbox.calls if method in ("CreateBox", "StartBrowser")]
    assert len(set(names)) == 4


def test_one_box_can_be_closed_and_an_id_the_conversation_did_not_open_is_never_closed() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(steps=[_browse])

    async def body(stack: Stack, _: PlaygroundService) -> None:
        mine = _conversation_id(await _chat(stack, "alice", {"scenarioId": "research-desk"}))
        agent.steps = []
        other = _conversation_id(await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"}))
        # A box of the same user that another client created: the same owner in agentbox.
        agentbox.boxes["box-elsewhere"] = {"owner": ALICE, "name": "mine-by-hand", "environment": "code"}

        # None of them is listed in this conversation.
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", mine)] == ["box-1", "br-1"]
        # Naming them closes nothing, and says nothing about them.
        assert await _close(stack, "alice", mine, ["box-2", "box-elsewhere", "no-such-box"]) == {}
        assert _closing(agentbox) == []
        # One box by its id: the browser stays.
        assert await _close(stack, "alice", mine, ["box-1"]) == {"closedBoxIds": ["box-1"]}
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", mine)] == ["br-1"]
        # "Everything" is everything of this conversation.
        assert await _close(stack, "alice", mine) == {"closedBoxIds": ["br-1"]}
        assert _closing(agentbox) == [("POST", "/v1/boxes/box-1:stop"), ("POST", "/v1/browsers/br-1:stop")]
        assert sorted(agentbox.boxes) == ["box-2", "box-elsewhere"]
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", other)] == ["box-2"]

    _run(playground_with(agent, agentbox=agentbox, connector=FakeConnector()), body)
    # Not even the shutdown touches what the playground did not create.
    assert sorted(agentbox.boxes) == ["box-elsewhere"]


def test_what_is_already_gone_counts_as_closed_and_a_close_that_fails_keeps_the_box_listed() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(steps=[lambda turn: _invoke(turn, "gone-0123456789abcdef")])

    async def body(stack: Stack, _: PlaygroundService) -> None:
        conversation = _conversation_id(await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"}))
        # agentbox ended both first: stopping answers 404, which is success.
        agentbox.expire("box-1")
        answer = await _close(stack, "alice", conversation)
        assert sorted(answer["closedBoxIds"]) == ["box-1", "gone-0123456789abcdef"] and "failedBoxIds" not in answer
        assert len(_closing(agentbox)) == 2

        # agentbox cannot be reached: the box stays tracked and can be closed again.
        agent.steps = []
        await _chat(stack, "alice", {"conversationId": conversation})
        agentbox.fail["StopBox"] = 503
        assert await _close(stack, "alice", conversation) == {"failedBoxIds": ["box-2"]}
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", conversation)] == ["box-2"]
        del agentbox.fail["StopBox"]
        assert await _close(stack, "alice", conversation) == {"closedBoxIds": ["box-2"]}

    _run(playground_with(agent, agentbox=agentbox), body)
    assert agentbox.boxes == {}


def test_closing_is_refused_while_the_turn_runs_and_for_a_conversation_that_is_not_the_callers() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(gate=asyncio.Event())

    async def body(stack: Stack, _: PlaygroundService) -> None:
        running = await ConnectStream.open(
            stack.app, CHAT, {"scenarioId": "code-interpreter-box", "message": "slow"}, token=token_for("alice")
        )
        conversation = (await running.take(3))[0]["started"]["conversationId"]
        refused = await call(stack.app, CLOSE, {"conversationId": conversation}, token=token_for("alice"))
        assert refused.status == 400 and refused.json()["code"] == "failed_precondition"
        info = error_info(refused.json()["details"])
        assert info is not None and info.reason == "TURN_IN_PROGRESS"
        # The list during a turn is what the turn has announced; agentbox is not asked.
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", conversation)] == ["box-1"]
        assert "ListBoxes" not in agentbox.names()

        for rpc in (LIST, CLOSE):
            for subject, conversation_id in (("bob", conversation), ("alice", "no-such-conversation")):
                other = await call(stack.app, rpc, {"conversationId": conversation_id}, token=token_for(subject))
                assert other.status == 404 and other.json()["code"] == "not_found"
            assert (await call(stack.app, rpc, {"conversationId": conversation})).status == 401
        assert (await call(stack.app, CLOSE_ALL, {})).status == 401
        assert _closing(agentbox) == []
        await running.cancel()

    _run(playground_with(agent, agentbox=agentbox), body)


def test_the_rest_paths_list_and_close() -> None:
    agentbox = FakeAgentbox()

    async def body(stack: Stack, _: PlaygroundService) -> None:
        conversation = _conversation_id(await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"}))
        headers = {"authorization": f"Bearer {token_for('alice')}", "content-type": "application/json"}
        listed = await request(stack.app, f"/v1/conversations/{conversation}/boxes", method="GET", headers=headers)
        assert listed.status == 200 and listed.json()["boxes"][0]["boxId"] == "box-1"
        closed = await request(stack.app, f"/v1/conversations/{conversation}/boxes:close", b"{}", headers=headers)
        assert closed.status == 200 and closed.json() == {"closedBoxIds": ["box-1"]}
        everything = await request(stack.app, "/v1/boxes:closeAll", b"{}", headers=headers)
        assert everything.status == 200 and everything.json() == {}

    _run(playground_with(ScriptedAgent(), agentbox=agentbox), body)


# ── closing by itself ─────────────────────────────────────────────────────────


def test_sign_out_closes_everything_of_every_conversation_of_the_user_and_of_nobody_else() -> None:
    agentbox, tokens = FakeAgentbox(), FakeTokens()
    agent = ScriptedAgent(steps=[_invoke])

    async def body(stack: Stack, playground: PlaygroundService) -> None:
        await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"})
        await _chat(stack, "alice", {"scenarioId": "sub-agent-box"})
        agent.steps = []
        await _chat(stack, "alice", {"scenarioId": "custom-image-box"})
        await _chat(stack, "bob", {"scenarioId": "code-interpreter-box"})
        assert "alice" in playground._session_tokens

        answer = await call(stack.app, CLOSE_ALL, {}, token=token_for("alice"))
        assert answer.status == 200
        assert sorted(answer.json()["closedBoxIds"]) == sorted(["box-1", "box-2", HANDLE, HANDLE])
        assert sorted(_closing(agentbox)) == [
            ("POST", f"/v1/agents/assistant/conversations/{HANDLE}:end"),
            ("POST", f"/v1/agents/assistant/conversations/{HANDLE}:end"),
            ("POST", "/v1/boxes/box-1:stop"),
            ("POST", "/v1/boxes/box-2:stop"),
        ]
        # Closed with alice's delegated token, while she still had a session; then nothing
        # of hers is kept to act with.
        assert {auth for method, auth, _ in agentbox.calls if method.startswith(("Stop", "End"))} == {ALICE}
        assert tokens.forgotten == ["alice"] and "alice" not in playground._session_tokens
        # bob's box is untouched.
        assert list(agentbox.boxes) == ["box-3"] and "bob" in playground._session_tokens

    _run(playground_with(agent, tokens=tokens, agentbox=agentbox), body)


def test_sign_out_ends_a_turn_that_is_still_running() -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(gate=asyncio.Event())
    opened_after: list[str] = []

    async def late(turn: Turn) -> None:
        try:
            await turn.own.browser_open("https://example.com/")
        except Exception as exc:
            opened_after.append(str(exc))

    agent.steps = [late]

    async def body(stack: Stack, _: PlaygroundService) -> None:
        running = await ConnectStream.open(
            stack.app, CHAT, {"scenarioId": "research-desk", "message": "slow"}, token=token_for("alice")
        )
        await running.take(3)
        answer = await call(stack.app, CLOSE_ALL, {}, token=token_for("alice"))
        assert answer.json() == {"closedBoxIds": ["box-1"]}
        assert agent.gate is not None
        agent.gate.set()
        await running.wait_closed()

    _run(playground_with(agent, agentbox=agentbox, connector=FakeConnector()), body)
    # The turn opened nothing after the close, and nothing is left open.
    assert opened_after == ["this conversation's boxes were closed; the turn is over"]
    assert "StartBrowser" not in agentbox.names() and agentbox.boxes == {} and agentbox.browsers == {}


def test_a_conversation_that_expires_has_its_boxes_closed_by_the_reaper() -> None:
    agentbox, tokens = FakeAgentbox(), FakeTokens()

    async def body(stack: Stack, playground: PlaygroundService) -> None:
        conversation = _conversation_id(await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"}))
        await playground.reap()
        assert _closing(agentbox) == []  # in use: nothing is closed
        playground._conversations.of("alice")[0].last_used -= 3 * 3600
        await playground.reap()
        assert _closing(agentbox) == [("POST", "/v1/boxes/box-1:stop")]
        assert agentbox.calls[-1][1] == ALICE
        gone = await call(stack.app, LIST, {"conversationId": conversation}, token=token_for("alice"))
        assert gone.status == 404
        # Closed once: the next round has nothing to do, and no session token is kept for nobody.
        await playground.reap()
        assert len(_closing(agentbox)) == 1 and playground._session_tokens == {}

    _run(playground_with(ScriptedAgent(), tokens=tokens, agentbox=agentbox), body)


def test_a_conversation_that_makes_room_for_a_newer_one_has_its_boxes_closed() -> None:
    agentbox = FakeAgentbox()
    config = PlaygroundConfig()
    config.limits.conversationsPerUser = 1

    async def body(stack: Stack, playground: PlaygroundService) -> None:
        await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"})
        await _chat(stack, "alice", {"scenarioId": "custom-image-box"})
        await asyncio.gather(*playground._background)
        assert _closing(agentbox) == [("POST", "/v1/boxes/box-1:stop")]
        assert list(agentbox.boxes) == ["box-2"]

    _run(playground_with(ScriptedAgent(), agentbox=agentbox, config=config), body)


def test_without_a_request_the_session_token_is_exchanged_again_and_without_one_nothing_is_called() -> None:
    agentbox, tokens = FakeAgentbox(), FakeTokens()

    async def body(stack: Stack, playground: PlaygroundService) -> None:
        await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"})
        await _chat(stack, "bob", {"scenarioId": "code-interpreter-box"})
        for conversation in playground._conversations.everything():
            conversation.last_used -= 3 * 3600
        # Long after the turn the delegated token has expired. alice's session token is still
        # taken by the authorization server; bob's is not.
        tokens.has_cached = False
        seen = len(tokens.seen)
        original = tokens.token_for

        async def token_for_(subject: str, user_token: str | None) -> str:
            tokens.fail = subject == "bob"
            return await original(subject, user_token)

        tokens.token_for = token_for_  # type: ignore[method-assign]
        before = len(agentbox.calls)
        await playground.reap()
        # alice's box is closed with a token exchanged for the session token of her last request.
        assert _closing(agentbox) == [("POST", "/v1/boxes/box-1:stop")]
        assert [(subject, token == token_for(subject)) for subject, token in tokens.seen[seen:]] == [
            ("alice", True),
            ("bob", True),
        ]
        # bob's box is left to agentbox's idle timeout: no call was made for it.
        assert [auth for _, auth, _ in agentbox.calls[before:]] == [ALICE]
        assert list(agentbox.boxes) == ["box-2"]

    _run(playground_with(ScriptedAgent(), tokens=tokens, agentbox=agentbox), body)


def test_a_shutdown_closes_what_is_tracked_within_its_bound(monkeypatch: pytest.MonkeyPatch) -> None:
    agentbox, agent = FakeAgentbox(), ScriptedAgent(steps=[_browse, _invoke])

    async def body(stack: Stack, _: PlaygroundService) -> None:
        await _chat(stack, "alice", {"scenarioId": "research-desk"})
        agent.steps = []
        await _chat(stack, "bob", {"scenarioId": "custom-image-box"})
        agentbox.boxes["box-elsewhere"] = {"owner": ALICE, "name": "mine-by-hand", "environment": "code"}
        assert _closing(agentbox) == []

    _run(playground_with(agent, agentbox=agentbox, connector=FakeConnector()), body)
    assert sorted(_closing(agentbox)) == [
        ("POST", f"/v1/agents/assistant/conversations/{HANDLE}:end"),
        ("POST", "/v1/boxes/box-1:stop"),
        ("POST", "/v1/boxes/box-2:stop"),
        ("POST", "/v1/browsers/br-1:stop"),
    ]
    assert list(agentbox.boxes) == ["box-elsewhere"] and agentbox.browsers == {}

    # The close starts when the server begins to drain, beside the drain, and is not done twice.
    draining = FakeAgentbox()

    async def drain(stack: Stack, playground: PlaygroundService) -> None:
        await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"})
        stack.services.begin_draining()
        stack.services.begin_draining()
        assert playground._shutdown is not None
        await playground._shutdown
        assert _closing(draining) == [("POST", "/v1/boxes/box-1:stop")]

    _run(playground_with(ScriptedAgent(), agentbox=draining), drain)
    assert _closing(draining) == [("POST", "/v1/boxes/box-1:stop")]

    # An agentbox that does not answer does not hold the shutdown longer than its bound.
    monkeypatch.setattr(playground_service, "SHUTDOWN_CLOSE_SECONDS", 0.2)
    hanging = FakeAgentbox()

    async def hang(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith(":stop"):
            await asyncio.sleep(30)
        return hanging(request)

    async def slow(stack: Stack, playground: PlaygroundService) -> None:
        playground._http = httpx.AsyncClient(transport=httpx.MockTransport(hang))
        await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"})

    started = asyncio.new_event_loop().time()
    _run(playground_with(ScriptedAgent()), slow)
    assert asyncio.new_event_loop().time() - started < 5


def test_the_end_of_a_turn_closes_no_box_and_releases_the_cdp_connection() -> None:
    agentbox, connector = FakeAgentbox(), FakeConnector()

    async def body(stack: Stack, _: PlaygroundService) -> None:
        conversation = _conversation_id(await _chat(stack, "alice", {"scenarioId": "research-desk"}))
        assert connector.pages[0].closed
        assert _closing(agentbox) == []
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", conversation)] == ["box-1", "br-1"]

    _run(playground_with(ScriptedAgent(steps=[_browse]), agentbox=agentbox, connector=connector), body)


# ── what agentbox ended first ─────────────────────────────────────────────────


def test_a_box_and_a_browser_that_agentbox_ended_are_not_listed_and_the_next_turn_opens_new_ones() -> None:
    agentbox, connector = FakeAgentbox(), FakeConnector()
    agent = ScriptedAgent(steps=[_browse])

    async def body(stack: Stack, _: PlaygroundService) -> None:
        first = await _chat(stack, "alice", {"scenarioId": "research-desk"})
        conversation = _conversation_id(first)
        assert _box_events(first) == [("opened", "box-1"), ("opened", "br-1")]
        # Their idle timeout in agentbox.
        agentbox.expire("box-1")
        agentbox.expire("br-1")
        # No ghosts.
        assert await _open_boxes(stack, "alice", conversation) == []
        second = await _chat(stack, "alice", {"conversationId": conversation})
        assert _box_events(second) == [("opened", "box-2"), ("opened", "br-2")]
        assert agent.turns[-1].box_id == "box-2"
        assert connector.connections[-1][0].endswith("/v1/browsers/br-2/cdp")

        # Noticed by the turn itself when the page did not ask in between.
        agentbox.expire("box-2")
        agentbox.expire("br-2")
        third = await _chat(stack, "alice", {"conversationId": conversation})
        assert _box_events(third) == [("closed", "box-2"), ("opened", "box-3"), ("closed", "br-2"), ("opened", "br-3")]
        assert [box["boxId"] for box in await _open_boxes(stack, "alice", conversation)] == ["box-3", "br-3"]

    _run(playground_with(agent, agentbox=agentbox, connector=connector), body)
    # Nothing that had ended was asked to stop, and what was open at the end is closed.
    assert sorted(_closing(agentbox)) == [("POST", "/v1/boxes/box-3:stop"), ("POST", "/v1/browsers/br-3:stop")]


def test_a_box_whose_creation_was_interrupted_is_found_by_its_name_and_closed() -> None:
    agentbox = FakeAgentbox()

    async def run() -> None:
        async with agentbox.client() as http:
            client = AgentboxClient(http, AGENTBOX_URL, "delegated:alice")
            conversation = _turn_of(http).conversation
            # The turn was stopped while agentbox was creating the box and starting the
            # browser: both exist there, and the playground never saw their ids.
            conversation.box.name = "playground-abc-1"
            await client.create_box("code", "playground-abc-1")
            conversation.browser._name = "playground-abc-b1"
            await client.start_browser("browser", "playground-abc-b1")
            await client.create_box("code", "somebody-elses")
            assert boxes.has_open(conversation) and boxes.opened_in(conversation) == []

            closed, failed = await boxes.close(client, conversation)
            assert sorted(closed) == ["box-1", "br-1"] and failed == []
            assert list(agentbox.boxes) == ["box-2"] and agentbox.browsers == {}
            assert not boxes.has_open(conversation)

            # A name under which nothing exists (the creation never reached agentbox) is dropped.
            conversation.box.name = "playground-abc-2"
            assert await boxes.refresh(client, conversation) == []
            assert not boxes.has_open(conversation)

    asyncio.run(run())


def test_an_agentbox_that_cannot_make_the_box_ends_the_turn_with_a_reason() -> None:
    agentbox, agent = FakeAgentbox(fail={"CreateBox": 429}), ScriptedAgent()

    async def body(stack: Stack, _: PlaygroundService) -> None:
        turn = await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"})
        assert [next(iter(m)) for m in turn] == ["started", "error", "done"]
        assert turn[1]["error"]["reason"] == "AGENTBOX_UNAVAILABLE"
        assert "as many boxes open" in turn[1]["error"]["message"]
        # agentbox does not answer the list: the page is told, not shown an empty list.
        del agentbox.fail["CreateBox"]
        conversation = _conversation_id(await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"}))
        agentbox.fail["ListBoxes"] = 503
        refused = await call(stack.app, LIST, {"conversationId": conversation}, token=token_for("alice"))
        assert refused.status == 503
        info = error_info(refused.json()["details"])
        assert info is not None and info.reason == "AGENTBOX_UNAVAILABLE"

    _run(playground_with(agent, agentbox=agentbox), body)
    assert len(agent.turns) == 1


# ── the desktop, for the person ───────────────────────────────────────────────


def test_open_desktop_starts_the_stream_and_answers_the_page_with_a_ticket_to_its_owner_only(
    caplog: pytest.LogCaptureFixture,
) -> None:
    agentbox = FakeAgentbox()

    async def body(stack: Stack, _: PlaygroundService) -> None:
        conversation = _conversation_id(await _chat(stack, "alice", {"scenarioId": "custom-image-box"}))
        answer = await call(stack.app, OPEN_DESKTOP, {"conversationId": conversation}, token=token_for("alice"))
        assert answer.status == 200, answer.body
        # E2B Desktop's address shape, view-only, on the port's own host, the ticket kept.
        assert answer.json() == {
            "url": "https://8081-box-1.boxes.example.com/vnc.html"
            "?ticket=TICKET-1&autoconnect=true&resize=scale&view_only=true",
            "expireTime": "2026-12-17T10:01:00Z",
        }
        # The same over REST.
        headers = {"authorization": f"Bearer {token_for('alice')}", "host": "api.example.com"}
        rest = await request(stack.app, f"/v1/conversations/{conversation}/desktop:open", b"{}", headers=headers)
        assert rest.status == 200 and "ticket=TICKET-1" in rest.json()["url"]
        # Another user's conversation looks like one that does not exist.
        other = await call(stack.app, OPEN_DESKTOP, {"conversationId": conversation}, token=token_for("bob"))
        assert other.status == 404 and "ticket" not in other.body.decode()

    _run(playground_with(ScriptedAgent(), agentbox=agentbox), body)
    asked = [call for call in agentbox.calls if call[0] in ("ExecuteCommand", "CreateBoxTicket")]
    assert asked[:2] == [
        ("ExecuteCommand", ALICE, {"boxId": "box-1", "command": "sanddesk stream start", "timeout": "120s"}),
        ("CreateBoxTicket", ALICE, {"purpose": "BOX_TICKET_PURPOSE_PORT", "port": 8081, "boxId": "box-1"}),
    ]
    assert all(auth == ALICE for _, auth, _ in asked)
    assert "TICKET-1" not in caplog.text


def test_open_desktop_is_refused_without_a_desktop_box_and_when_agentbox_or_the_stream_says_no() -> None:
    agentbox = FakeAgentbox()

    async def body(stack: Stack, _: PlaygroundService) -> None:
        async def refusal(conversation: str) -> tuple[int, str]:
            answer = await call(stack.app, OPEN_DESKTOP, {"conversationId": conversation}, token=token_for("alice"))
            info = error_info(answer.json().get("details", []))
            assert "ticket" not in answer.body.decode()
            return answer.status, info.reason if info else ""

        # A scenario whose box is not the desktop, and one without a box.
        code = _conversation_id(await _chat(stack, "alice", {"scenarioId": "code-interpreter-box"}))
        assert await refusal(code) == (400, "NO_DESKTOP")
        search = _conversation_id(await _chat(stack, "alice", {"scenarioId": "search-box"}))
        assert await refusal(search) == (400, "NO_DESKTOP")

        desktop = _conversation_id(await _chat(stack, "alice", {"scenarioId": "custom-image-box"}))
        # The command says it failed: one JSON object with `error`.
        agentbox.stream = (1, '{"error": "Could not start Xvfb"}\n')
        assert await refusal(desktop) == (503, "DESKTOP_UNAVAILABLE")
        agentbox.stream = (0, '{"port": 8081, "path": "/vnc.html"}\n')
        # Policy lets only people open a port, not an agent acting for them.
        agentbox.fail["CreateBoxTicket"] = 403
        assert await refusal(desktop) == (403, "DESKTOP_NOT_ALLOWED")
        del agentbox.fail["CreateBoxTicket"]
        # The box was closed: there is nothing to open.
        await _close(stack, "alice", desktop)
        assert await refusal(desktop) == (400, "NO_DESKTOP")

    _run(playground_with(ScriptedAgent(), agentbox=agentbox), body)
