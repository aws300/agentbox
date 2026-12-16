"""What a conversation opened in agentbox, and closing it.

A conversation opens up to three kinds of things, and the playground closes what it opened:

    a box            one per conversation, created HERE before the turn (`ensure_box`) and
                     handed to the agent by id. The model has no `box_create`, so the id the
                     playground tracks is the only box the conversation has.
    a cloud browser  one per conversation, started by the playground's own browser tools
                     (browser.py).
    a conversation   with a managed agent. The model starts it (`agent_invoke`), because the
                     handle only exists once a message was sent; it is read from the tool's
                     result (`track_sub_agent`).

The rules, all of them here:

    - Only what is tracked is ever listed or closed. agentbox lists the boxes of the pair
      (user, acting agent), which are also those of the user's other conversations and of
      other clients; that list is used to look up tracked ids and for nothing else.
    - A box and a browser are created under a name generated here, a new one for every
      creation: agentbox keeps the name of a stopped box for a while. A creation whose answer
      never arrived (the turn was stopped meanwhile) is found again by that name.
    - "Not found" is "closed": agentbox ended it first, after its idle timeout.
    - A close that fails keeps the thing tracked, so that it stays listed and can be closed
      again.
"""

from __future__ import annotations

import asyncio
import re
import time
from dataclasses import dataclass
from typing import TYPE_CHECKING

from google.protobuf.timestamp_pb2 import Timestamp

from app.playground.agentbox import AgentboxClient, AgentboxError, Listed
from infra.logging import get_logger
from playground.v1 import playground_pb2

if TYPE_CHECKING:
    from app.playground.conversations import Conversation

log = get_logger(__name__)

CODE_INTERPRETER = playground_pb2.BOX_KIND_CODE_INTERPRETER
BROWSER = playground_pb2.BOX_KIND_BROWSER
CUSTOM_IMAGE = playground_pb2.BOX_KIND_CUSTOM_IMAGE
SUB_AGENT = playground_pb2.BOX_KIND_SUB_AGENT

_STATES = {
    "starting": playground_pb2.BOX_STATE_STARTING,
    "open": playground_pb2.BOX_STATE_OPEN,
    "closing": playground_pb2.BOX_STATE_CLOSING,
}
_AGENT_NAME = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
_HANDLE = re.compile(r"^[A-Za-z0-9_-]{8,64}$")


@dataclass(slots=True)
class Opened:
    """One thing a conversation opened and has not closed."""

    kind: playground_pb2.BoxKind
    # The id in agentbox; for a conversation with a managed agent, its handle.
    box_id: str
    # The environment of a box or a browser; the name of a managed agent.
    name: str
    # time.time() at which the playground opened it.
    opened_at: float
    state: playground_pb2.BoxState = playground_pb2.BOX_STATE_OPEN

    def message(self) -> playground_pb2.OpenBox:
        open_time = Timestamp()
        open_time.FromSeconds(int(self.opened_at))
        return playground_pb2.OpenBox(
            box_id=self.box_id, kind=self.kind, name=self.name, state=self.state, open_time=open_time
        )


@dataclass(slots=True)
class BoxSlot:
    """The one box of a conversation.

    ``name`` is set before agentbox is asked to create the box and ``box_id`` when it has
    answered, so a creation that was interrupted in between still has a name to be found by.
    """

    kind: playground_pb2.BoxKind = playground_pb2.BOX_KIND_UNSPECIFIED
    environment: str = ""
    name: str = ""
    box_id: str = ""
    opened_at: float = 0.0
    # Counts the creations: every one gets a name of its own.
    generation: int = 0

    def clear(self) -> None:
        self.name, self.box_id, self.opened_at = "", "", 0.0

    def opened(self) -> Opened | None:
        if not self.box_id:
            return None
        return Opened(self.kind, self.box_id, self.environment, self.opened_at)


def has_open(conversation: Conversation) -> bool:
    """True when the conversation may have something open in agentbox."""
    browser = conversation.browser
    return bool(conversation.box.name or browser.started or browser.pending_name or conversation.sub_agents)


def opened_in(conversation: Conversation) -> list[Opened]:
    """What the conversation has open, as far as the playground knows: box, browser, sub-agents."""
    opened: list[Opened] = []
    box = conversation.box.opened()
    if box is not None:
        opened.append(box)
    browser = conversation.browser
    if browser.started:
        opened.append(Opened(BROWSER, browser.browser_id, browser.environment, browser.opened_at))
    opened.extend(conversation.sub_agents.values())
    return opened


async def ensure_box(
    agentbox: AgentboxClient,
    conversation: Conversation,
    environment: str,
    kind: playground_pb2.BoxKind,
) -> tuple[str, Opened]:
    """The conversation's box, created when there is none, or none any more.

    Returns the id of a box that agentbox has ended since the last turn ("" when there was
    none) and the box to use now. Called before every turn of a scenario that works in a
    box, so the agent is told an id that exists and never has to create or find the box.
    """
    slot = conversation.box
    gone = ""
    if slot.box_id:
        if any(box.resource_id == slot.box_id and box.usable for box in await agentbox.list_boxes()):
            opened = slot.opened()
            assert opened is not None
            return "", opened
        # agentbox stopped it (idle timeout, lifetime) or somebody else did.
        gone = slot.box_id
        slot.clear()
    slot.kind, slot.environment = kind, environment
    # A name that is already set is a creation whose answer never arrived: asking again
    # with the same name joins it. If that box has ended meanwhile, a new name is taken.
    for _ in range(2):
        if not slot.name:
            slot.generation += 1
            slot.name = f"{conversation.resource_name}-{slot.generation}"
        created = await agentbox.create_box(environment, slot.name)
        if created.resource_id and created.usable:
            slot.box_id, slot.opened_at = created.resource_id, time.time()
            return gone, Opened(kind, slot.box_id, environment, slot.opened_at, _STATES[created.state])
        slot.clear()
    raise AgentboxError("unavailable", "agentbox did not return a box that can be used")


async def _adopt_pending(agentbox: AgentboxClient, conversation: Conversation) -> None:
    """Find a box or a browser whose creation was interrupted, by the name it was asked under."""
    slot, browser = conversation.box, conversation.browser
    if slot.name and not slot.box_id:
        found = [box for box in await agentbox.list_boxes() if box.name == slot.name and box.usable]
        if found:
            slot.box_id, slot.opened_at = found[0].resource_id, slot.opened_at or time.time()
        else:
            slot.clear()
    if browser.pending_name:
        found = [b for b in await agentbox.list_browsers() if b.name == browser.pending_name and b.usable]
        if found:
            browser.adopt(found[0].resource_id)
        else:
            await browser.release()


async def refresh(agentbox: AgentboxClient, conversation: Conversation) -> list[Opened]:
    """What the conversation still has open, checked against agentbox.

    A box or a browser that agentbox no longer lists has ended and is forgotten. A
    conversation with a managed agent cannot be listed: it is reported as the playground
    knows it.
    """
    await _adopt_pending(agentbox, conversation)
    slot, browser = conversation.box, conversation.browser
    states: dict[str, playground_pb2.BoxState] = {}
    if slot.box_id:
        states.update(_usable(await agentbox.list_boxes()))
        if slot.box_id not in states:
            slot.clear()
    if browser.started:
        listed = _usable(await agentbox.list_browsers())
        states.update(listed)
        if browser.browser_id not in listed:
            await browser.release()
    opened = opened_in(conversation)
    for item in opened:
        item.state = states.get(item.box_id, item.state)
    return opened


def _usable(listed: list[Listed]) -> dict[str, playground_pb2.BoxState]:
    return {item.resource_id: _STATES[item.state] for item in listed if item.state}


async def close(
    agentbox: AgentboxClient, conversation: Conversation, only: set[str] | None = None
) -> tuple[list[str], list[str]]:
    """Close what the conversation opened: all of it, or the ids in ``only``.

    Returns the ids that are closed (or were gone already) and the ids that could not be
    closed. An id in ``only`` that the conversation did not open is not touched: the caller
    may hold ids of other conversations, and agentbox would close those too.
    """
    try:
        await _adopt_pending(agentbox, conversation)
    except AgentboxError as exc:
        # The names stay, so the next close looks again.
        log.warning("playground.pending_not_resolved", code=exc.code)
    targets = [item for item in opened_in(conversation) if only is None or item.box_id in only]
    results = await asyncio.gather(*(_close_one(agentbox, conversation, item) for item in targets))
    closed = [item.box_id for item, ok in zip(targets, results, strict=True) if ok]
    failed = [item.box_id for item, ok in zip(targets, results, strict=True) if not ok]
    return closed, failed


async def _close_one(agentbox: AgentboxClient, conversation: Conversation, item: Opened) -> bool:
    try:
        if item.kind == BROWSER:
            # The CDP connection first: it is the playground's own.
            await conversation.browser.disconnect()
            await agentbox.stop_browser(item.box_id)
        elif item.kind == SUB_AGENT:
            await agentbox.end_conversation(item.name, item.box_id)
        else:
            await agentbox.stop_box(item.box_id)
    except AgentboxError as exc:
        if exc.code != "not_found":
            log.warning("playground.close_failed", kind=playground_pb2.BoxKind.Name(item.kind), code=exc.code)
            return False
    # Closed, or gone already: no longer the conversation's.
    if item.kind == BROWSER:
        if conversation.browser.browser_id == item.box_id:
            await conversation.browser.release()
    elif item.kind == SUB_AGENT:
        conversation.sub_agents.pop(item.box_id, None)
    elif conversation.box.box_id == item.box_id:
        conversation.box.clear()
    return True


def track_sub_agent(conversation: Conversation, agent: str, handle: str) -> Opened | None:
    """Remember a conversation with a managed agent; returns it when it is a new one.

    Both values come out of a tool call of the model and its result, so they are checked
    for shape. A handle that is not one costs nothing: ending it later answers "not found".
    """
    if not _AGENT_NAME.match(agent) or not _HANDLE.match(handle) or handle in conversation.sub_agents:
        return None
    opened = Opened(SUB_AGENT, handle, agent, time.time())
    conversation.sub_agents[handle] = opened
    return opened
