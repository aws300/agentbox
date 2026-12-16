"""Errors raised by the agentbox client."""

from __future__ import annotations

import email.utils
import json
import time
from collections.abc import Mapping
from typing import Any

__all__ = [
    "AgentboxError",
    "AlreadyExistsError",
    "FailedPreconditionError",
    "InvalidArgumentError",
    "NotFoundError",
    "PermissionDeniedError",
    "ResourceExhaustedError",
    "StreamIncompleteError",
    "UnauthenticatedError",
    "UnavailableError",
    "UnimplementedError",
]


class AgentboxError(Exception):
    """Any error answered by agentbox.

    Attributes:
        code: the Connect error code, for example ``"not_found"``.
        http_status: the HTTP status, or 200 for an error at the end of a stream.
        message: the server's explanation. agentbox never puts a token, a ticket or an
            address in it.
        retry_after: the server's retry hint in seconds, or ``None``.
    """

    code = "unknown"

    def __init__(
        self, message: str, *, code: str | None = None, http_status: int = 0, retry_after: float | None = None
    ) -> None:
        super().__init__(message)
        self.message = message
        if code is not None:
            self.code = code
        self.http_status = http_status
        self.retry_after = retry_after

    def __str__(self) -> str:
        return f"{self.code}: {self.message}" if self.message else self.code


class InvalidArgumentError(AgentboxError):
    """400: the request is malformed."""

    code = "invalid_argument"


class UnauthenticatedError(AgentboxError):
    """401: the token is missing, invalid or expired. Obtain a new token."""

    code = "unauthenticated"


class PermissionDeniedError(AgentboxError):
    """403: the token lacks the scope of the action, or a policy denies it."""

    code = "permission_denied"


class NotFoundError(AgentboxError):
    """404: the resource does not exist, or is not yours. The two are never told apart."""

    code = "not_found"


class AlreadyExistsError(AgentboxError):
    """409: the name is used with other parameters, or still retained after a stop."""

    code = "already_exists"


class ResourceExhaustedError(AgentboxError):
    """429: over quota or rate limit. See ``retry_after``."""

    code = "resource_exhausted"


class FailedPreconditionError(AgentboxError):
    """The environment of the resource does not support the operation."""

    code = "failed_precondition"


class UnavailableError(AgentboxError):
    """503: a dependency is unavailable, or the result of a creation is not known yet.

    A named creation may be retried as is. An execution that got this error must not be
    replayed blindly: it may have run.
    """

    code = "unavailable"


class UnimplementedError(AgentboxError):
    """501: the operation is not implemented by this deployment."""

    code = "unimplemented"


class StreamIncompleteError(AgentboxError):
    """A stream ended before the server finished it. The result is unknown and the call was
    not retried."""

    code = "unknown"


_BY_CODE: dict[str, type[AgentboxError]] = {
    cls.code: cls
    for cls in (
        InvalidArgumentError,
        UnauthenticatedError,
        PermissionDeniedError,
        NotFoundError,
        AlreadyExistsError,
        ResourceExhaustedError,
        FailedPreconditionError,
        UnavailableError,
        UnimplementedError,
    )
}

_GRPC_CODES = [
    "ok", "canceled", "unknown", "invalid_argument", "deadline_exceeded", "not_found",
    "already_exists", "permission_denied", "resource_exhausted", "failed_precondition",
    "aborted", "out_of_range", "unimplemented", "internal", "unavailable", "data_loss",
    "unauthenticated",
]  # fmt: skip

_BY_STATUS = {
    400: "invalid_argument",
    401: "unauthenticated",
    403: "permission_denied",
    404: "not_found",
    409: "already_exists",
    422: "failed_precondition",
    429: "resource_exhausted",
    499: "canceled",
    501: "unimplemented",
    502: "unavailable",
    503: "unavailable",
    504: "deadline_exceeded",
}


def parse_retry_after(value: str | None) -> float | None:
    """Read a Retry-After value: delay-seconds or an HTTP date."""
    if not value:
        return None
    value = value.strip()
    if value.isdigit():
        return float(value)
    try:
        when = email.utils.parsedate_to_datetime(value)
    except (TypeError, ValueError):
        return None
    return max(when.timestamp() - time.time(), 0.0)


def _code_of(raw: Any) -> str | None:
    if isinstance(raw, str) and raw:
        return raw
    if isinstance(raw, int) and not isinstance(raw, bool) and 0 < raw < len(_GRPC_CODES):
        return _GRPC_CODES[raw]
    return None


def make_error(code: str, message: str, http_status: int, retry_after: float | None) -> AgentboxError:
    cls = _BY_CODE.get(code, AgentboxError)
    return cls(message, code=code, http_status=http_status, retry_after=retry_after)


def error_from_response(status: int, headers: Mapping[str, str], body: bytes) -> AgentboxError:
    """Build the error of a non-200 response (Connect error JSON, or anything else)."""
    code = _BY_STATUS.get(status, "unknown")
    message = ""
    try:
        data = json.loads(body) if body else None
    except ValueError:
        data = None
    if isinstance(data, dict):
        code = _code_of(data.get("code")) or code
        if isinstance(data.get("message"), str):
            message = data["message"]
    return make_error(code, message or f"HTTP {status}", status, parse_retry_after(headers.get("retry-after")))


def error_from_end_stream(err: Mapping[str, Any], metadata: Mapping[str, Any] | None) -> AgentboxError:
    """Build the error carried by a Connect end-of-stream message."""
    retry_after = None
    for key, values in (metadata or {}).items():
        if key.lower() == "retry-after" and values:
            retry_after = parse_retry_after(values[0] if isinstance(values, list) else str(values))
    raw = err.get("message")
    message = raw if isinstance(raw, str) else ""
    return make_error(_code_of(err.get("code")) or "unknown", message, 200, retry_after)
