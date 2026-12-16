"""Shared ASGI callable types for the Connect HTTP stack."""

from __future__ import annotations

from collections.abc import Awaitable, Callable
from typing import Any

type ASGIReceive = Callable[[], Awaitable[dict[str, Any]]]
type ASGISend = Callable[[dict[str, Any]], Awaitable[None]]
type ASGIApp = Callable[[dict[str, Any], ASGIReceive, ASGISend], Awaitable[None]]
