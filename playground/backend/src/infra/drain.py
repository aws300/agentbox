"""The moment the server starts to drain (contracts/shutdown.md, phase 2).

One object shared by both transports: the lifecycle sets it once ``PRE_STOP`` has passed,
the interceptors end every open server stream with ``UNAVAILABLE`` / ``server is draining``
when it is set and refuse calls that still arrive, and the export queue stops accepting.
"""

from __future__ import annotations

import asyncio

DRAINING_MESSAGE = "server is draining"


class Drain:
    def __init__(self) -> None:
        self._event = asyncio.Event()

    @property
    def started(self) -> bool:
        return self._event.is_set()

    def start(self) -> None:
        self._event.set()

    async def wait(self) -> None:
        await self._event.wait()
