"""Who is calling: request-scoped state set by the auth layer and read by services."""

from __future__ import annotations

from contextvars import ContextVar

from connectrpc.code import Code
from connectrpc.errors import ConnectError

from infra.oidc import Claims

# Subject every call is attributed to while authentication is disabled (empty auth DSN).
GUEST_SUBJECT = "guest"

_subject: ContextVar[str | None] = ContextVar("rpc_subject", default=None)
_validated: ContextVar[tuple[str, Claims] | None] = ContextVar("rpc_validated_token", default=None)


def set_subject(subject: str | None) -> None:
    _subject.set(subject)


def current_subject() -> str:
    """The authenticated subject of the running RPC ("guest" in guest mode).

    Raises UNAUTHENTICATED when there is none, which only happens when a service that owns
    per-user data is reached through a public RPC or with a token that has no ``sub``.
    """
    subject = _subject.get()
    if not subject:
        raise ConnectError(Code.UNAUTHENTICATED, "request has no authenticated subject")
    return subject


def remember_validated(token: str, claims: Claims) -> None:
    """Keep the claims of a token validated earlier in this request.

    The cookie middleware, the auth interceptor and GetUserInfo all need the claims of the
    same bearer token; this lets the first one pay for the signature check.
    """
    _validated.set((token, claims))


def validated_claims(token: str) -> Claims | None:
    remembered = _validated.get()
    if remembered is not None and remembered[0] == token:
        return remembered[1]
    return None


def current_token() -> str | None:
    """The bearer token the running RPC was authenticated with (None in guest mode).

    It is the session's access token. A service reads it for one purpose: to act for the
    user at the authorization server (app/playground/delegation.py). It is never logged
    and never sent anywhere else.
    """
    remembered = _validated.get()
    return remembered[0] if remembered is not None else None


def reset_request_state() -> None:
    """Called at the start of every request so nothing survives a reused task context."""
    _subject.set(None)
    _validated.set(None)
