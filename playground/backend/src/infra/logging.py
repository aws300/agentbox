"""app.logging — structlog setup.

Emits the SAME JSON schema as the Go backend (common-go/log, which uses
log/slog's JSONHandler) so both backends are indistinguishable to the shared
log pipeline (fluent-bit → Loki) and to Grafana's `| json` parsing:

    {"time":"2026-07-12T10:20:30.123456789Z","level":"INFO","msg":"...", ...}

Field parity with Go slog:
  - "time"  RFC3339 / ISO-8601, UTC, 'Z' suffix (slog's default time format)
  - "level" UPPERCASE (DEBUG/INFO/WARN/ERROR)
  - "msg"   the log message (structlog's event, renamed)
Extra structured kwargs are added as top-level keys, exactly like slog's
attributes and common-go's .With(...) tags.
"""

from __future__ import annotations

import datetime
import logging
import sys
from typing import Any

import structlog
from structlog.types import EventDict, Processor, WrappedLogger


def _uppercase_level(
    logger: WrappedLogger,
    method_name: str,
    event_dict: EventDict,
) -> EventDict:
    if "level" in event_dict:
        lvl = event_dict["level"].upper()
        # Match Go slog's level names exactly (Python logging uses WARNING).
        if lvl == "WARNING":
            lvl = "WARN"
        event_dict["level"] = lvl
    return event_dict


def _utc_timestamp(
    logger: WrappedLogger,
    method_name: str,
    event_dict: EventDict,
) -> EventDict:
    """Stamp "time" as UTC RFC3339 with a 'Z' suffix, matching Go's slog output.

    structlog's built-in ISO TimeStamper emits a '+00:00' offset; Go's slog emits
    'Z'. Normalizing here keeps the two backends byte-compatible for the same
    instant so downstream parsers/queries need no per-language special casing.
    """
    now = datetime.datetime.now(datetime.UTC)
    event_dict["time"] = now.strftime("%Y-%m-%dT%H:%M:%S.") + f"{now.microsecond * 1000:09d}Z"
    return event_dict


def configure_logging(level: str = "info", fmt: str = "json") -> None:
    log_level = getattr(logging, level.upper(), logging.INFO)
    logging.basicConfig(
        format="%(message)s",
        stream=sys.stdout,
        level=log_level,
    )

    processors: list[Processor] = [
        structlog.contextvars.merge_contextvars,
        structlog.stdlib.add_log_level,
        structlog.processors.UnicodeDecoder(),
        _uppercase_level,
        structlog.stdlib.add_logger_name,
        # UTC 'Z'-suffixed timestamp to match Go slog exactly (see _utc_timestamp).
        _utc_timestamp,
        structlog.processors.StackInfoRenderer(),
        structlog.processors.format_exc_info,
        structlog.processors.EventRenamer(to="msg"),
    ]

    if fmt == "json":
        processors.append(structlog.processors.JSONRenderer())
    else:
        processors.append(structlog.dev.ConsoleRenderer())

    structlog.configure(
        processors=processors,
        wrapper_class=structlog.make_filtering_bound_logger(log_level),
        context_class=dict,
        # IMPORTANT: use stdlib.LoggerFactory (NOT PrintLoggerFactory) — required for
        # add_logger_name processor which calls logger.name (PrintLogger has no .name)
        logger_factory=structlog.stdlib.LoggerFactory(),
        cache_logger_on_first_use=True,
    )


def get_logger(name: str) -> structlog.BoundLogger:
    return structlog.get_logger(name)  # type: ignore[no-any-return]


def inject(**fields: Any) -> None:
    """Append fields to the CURRENT request's structured log line.

    This is the Python parity of common-go's ``log.Inject(ctx, {...})``: instead
    of emitting a *new* log line, request handlers enrich the single per-request
    access log with business context (e.g. ``email``, ``grant_type``,
    ``aws_account``, ``trace_id``). Fewer log lines, all fields queryable
    together — the exact same philosophy as the Go backend.

    Implementation: structlog context-local variables. ``merge_contextvars`` (the
    first processor configured in :func:`configure_logging`) folds whatever is
    bound here into every subsequent event emitted in the SAME async task —
    including the access-log line emitted by ``_AccessLogMiddleware`` when the
    request finishes. Because asyncio copies the context per task, bindings are
    naturally isolated per request.

    Go takes an explicit ``context.Context``; Python threads the request context
    implicitly via contextvars, so no ctx argument is needed — but the intent
    ("attach to the ongoing request's log, don't start a new one") is identical.
    """
    structlog.contextvars.bind_contextvars(**fields)


def clear_context() -> None:
    """Reset all injected contextvars.

    Called once at the very start of each request (by ``_AccessLogMiddleware``)
    so fields injected by one request can never leak into another handled on the
    same worker/task.
    """
    structlog.contextvars.clear_contextvars()
