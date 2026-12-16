"""Graceful-shutdown timing, read from the same environment as the Go and Rust backends.

PRE_STOP          Wait between "not ready" and "stop accepting", so load balancers observe
                  the readiness flip first. Go duration ("10s", "1m30s"). Unset, "0" or a
                  negative value means no wait; unparsable means 1m; capped at 5m.
                  (common-go grpcmux.preStopDelay.)
SHUTDOWN_TIMEOUT  Budget for in-flight requests once the listeners stop accepting.
                  Go duration, default 30s. (backend-rust shutdown::drain_timeout.)
GRACEFUL_TIMEOUT  Upper bound for the whole shutdown, pre-stop wait included.
                  Go duration, default 6m. (common-go graceful.timeoutFromEnv.)
"""

from __future__ import annotations

import os
import re
from dataclasses import dataclass

_UNITS = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "μs": 1e-6, "ms": 1e-3, "s": 1.0, "m": 60.0, "h": 3600.0}
_DURATION_PART = re.compile(r"(\d+(?:\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)")

_PRE_STOP_FALLBACK = 60.0
_PRE_STOP_MAX = 300.0
_DEFAULT_DRAIN = 30.0
_DEFAULT_GRACEFUL = 360.0


def parse_go_duration(text: str) -> float | None:
    """Seconds for a Go ``time.ParseDuration`` string, or None when it does not parse."""
    text = text.strip()
    sign = -1.0 if text.startswith("-") else 1.0
    body = text.lstrip("+-")
    if body == "0":
        return 0.0
    total, position = 0.0, 0
    for part in _DURATION_PART.finditer(body):
        if part.start() != position:
            return None
        total += float(part.group(1)) * _UNITS[part.group(2)]
        position = part.end()
    if position == 0 or position != len(body):
        return None
    return sign * total


@dataclass(frozen=True, slots=True)
class ShutdownTimings:
    pre_stop: float
    drain: float
    # Upper bound for the whole shutdown; a safety net a normal shutdown never reaches.
    graceful: float = _DEFAULT_GRACEFUL

    @classmethod
    def from_env(cls) -> ShutdownTimings:
        graceful = parse_go_duration(os.environ.get("GRACEFUL_TIMEOUT", ""))
        if graceful is None or graceful <= 0:
            graceful = _DEFAULT_GRACEFUL

        pre_stop = 0.0
        raw_pre_stop = os.environ.get("PRE_STOP", "")
        if raw_pre_stop:
            parsed = parse_go_duration(raw_pre_stop)
            pre_stop = _PRE_STOP_FALLBACK if parsed is None else min(max(parsed, 0.0), _PRE_STOP_MAX)
        pre_stop = min(pre_stop, graceful)

        drain = parse_go_duration(os.environ.get("SHUTDOWN_TIMEOUT", ""))
        if drain is None or drain <= 0:
            drain = _DEFAULT_DRAIN
        return cls(pre_stop=pre_stop, drain=min(drain, graceful - pre_stop), graceful=graceful)
