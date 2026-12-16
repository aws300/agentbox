"""Conversations: per signed-in user, in process memory, with a cap and a time to live.

A conversation keeps what makes a follow-up turn continue the previous one: its scenario,
the Claude Agent SDK session id, and what it opened in agentbox (its box, its cloud browser,
its conversations with a managed agent; boxes.py). It is looked up by (owner, id), so
an id of another user's conversation finds nothing. The owner is the subject of the
verified sign-in session; no request can name one.

A conversation that is dropped (it expired, or made room for a newer one) is kept aside
until the service has closed what it opened (``take_retired``).

One process holds all of it, so the playground runs as one replica.
"""

from __future__ import annotations

import asyncio
import secrets
import time
from collections.abc import Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field

from app.playground.boxes import BoxSlot, Opened, has_open
from app.playground.browser import CloudBrowser, Connector, connect_with_playwright
from app.playground.scenarios import Scenario


class TurnInProgressError(Exception):
    """The user already has a turn running."""


@dataclass(slots=True)
class RunningTurn:
    """The one turn a user has running."""

    conversation_id: str = ""
    # Set when the user's boxes were all closed under it (sign-out): the turn ends at once.
    stopped: bool = False


@dataclass(slots=True)
class Conversation:
    conversation_id: str
    owner: str
    scenario: Scenario
    browser: CloudBrowser
    # The beginning of every name this conversation creates a box or a browser under in
    # agentbox. Random and generated here: nothing else can hold a name that starts with it.
    resource_name: str
    # What the conversation opened in agentbox besides the browser (boxes.py).
    box: BoxSlot = field(default_factory=BoxSlot)
    sub_agents: dict[str, Opened] = field(default_factory=dict)
    # Held while what the conversation has open is created, listed or closed.
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    # Set after the first turn; the next turn resumes it.
    session_id: str = ""
    # The box id the session was last told to use ("" before the first turn, and in a
    # scenario without a box). A turn that finds another box says so (agent.sdk_message).
    session_box_id: str = ""
    last_used: float = field(default_factory=time.monotonic)


class Conversations:
    def __init__(
        self,
        *,
        max_per_owner: int,
        ttl_seconds: float,
        browser_environment: str,
        connect: Connector = connect_with_playwright,
    ) -> None:
        self._max_per_owner = max_per_owner
        self._ttl = ttl_seconds
        self._browser_environment = browser_environment
        self._connect = connect
        self._conversations: dict[tuple[str, str], Conversation] = {}
        self._running: dict[str, RunningTurn] = {}
        # Conversations that were dropped while something they opened may still be open.
        self._retired: list[Conversation] = []

    def start(self, owner: str, scenario: Scenario) -> Conversation:
        """A new conversation; the owner's oldest ones make room for it."""
        self._expire()
        mine = sorted((c for c in self._conversations.values() if c.owner == owner), key=lambda c: c.last_used)
        while len(mine) >= self._max_per_owner:
            self._drop(mine.pop(0))
        conversation_id = secrets.token_urlsafe(12)
        resource_name = "playground-" + secrets.token_hex(6)
        conversation = Conversation(
            conversation_id=conversation_id,
            owner=owner,
            scenario=scenario,
            browser=CloudBrowser(self._browser_environment, resource_name, self._connect),
            resource_name=resource_name,
        )
        self._conversations[(owner, conversation_id)] = conversation
        return conversation

    def get(self, owner: str, conversation_id: str) -> Conversation | None:
        self._expire()
        conversation = self._conversations.get((owner, conversation_id))
        if conversation is not None:
            conversation.last_used = time.monotonic()
        return conversation

    def peek(self, owner: str, conversation_id: str) -> Conversation | None:
        """Like ``get``, for a look that is not a use: it does not keep the conversation alive."""
        self._expire()
        return self._conversations.get((owner, conversation_id))

    def of(self, owner: str) -> list[Conversation]:
        """The owner's conversations, with the dropped ones that still have something open."""
        mine = [c for c in self._conversations.values() if c.owner == owner]
        return mine + [c for c in self._retired if c.owner == owner]

    def everything(self) -> list[Conversation]:
        """Every conversation of every owner, with the dropped ones: for the shutdown."""
        return [*self._conversations.values(), *self._retired]

    @contextmanager
    def turn(self, owner: str) -> Iterator[RunningTurn]:
        """Hold the owner's one turn; a second one at the same time is refused."""
        if owner in self._running:
            raise TurnInProgressError
        running = self._running[owner] = RunningTurn()
        try:
            yield running
        finally:
            del self._running[owner]

    def running(self, owner: str) -> RunningTurn | None:
        return self._running.get(owner)

    def idle_browsers(self, idle_seconds: float) -> list[Conversation]:
        """Conversations whose cloud browser should be stopped now: unused for a while."""
        self._expire()
        deadline = time.monotonic() - idle_seconds
        return [
            c
            for c in self._conversations.values()
            if c.browser.started and c.browser.last_used < deadline and c.owner not in self._running
        ]

    def take_retired(self) -> list[Conversation]:
        """Dropped conversations whose boxes are still to be closed; each is handed out once."""
        self._expire()
        retired, self._retired = self._retired, []
        return retired

    def _drop(self, conversation: Conversation) -> None:
        del self._conversations[(conversation.owner, conversation.conversation_id)]
        if has_open(conversation):
            self._retired.append(conversation)

    def _expire(self) -> None:
        deadline = time.monotonic() - self._ttl
        for conversation in [c for c in self._conversations.values() if c.last_used < deadline]:
            if conversation.owner not in self._running:
                self._drop(conversation)
