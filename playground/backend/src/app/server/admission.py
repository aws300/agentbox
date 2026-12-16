"""Who may call, and how often: the part of the request path that runs before a handler.

    HTTP port:  rate limit (ip rules) -> authentication -> rate limit (subject rules)
    gRPC port:  rate limit (ip rules) -> authentication -> validation -> rate limit (subject rules)

(contracts/rate-limiting.md, section 8.) ``Admission`` is the one implementation both ports
use, so they cannot drift apart: the Connect interceptors, the native gRPC interceptor and
the REST router (for a path that is no RPC) all call it. It also refuses calls that arrive
once the server drains.
"""

from __future__ import annotations

from collections.abc import Sequence
from contextvars import ContextVar
from dataclasses import dataclass, field

from connectrpc.code import Code
from connectrpc.errors import ConnectError
from google.rpc import error_details_pb2

from app.server.identity import GUEST_SUBJECT, remember_validated, set_subject, validated_claims
from app.server.rpc import error_detail
from infra import ratelimit
from infra.drain import DRAINING_MESSAGE, Drain
from infra.logging import inject
from infra.oidc import AccessDeniedError, OIDCProvider
from infra.ratelimit import Decision, Limiter, Stage
from infra.timeouts import Timeouts

# RPCs that are callable without credentials. This is the only list: both ports and the
# cookie middleware read it, so making an RPC public is one line here.
PUBLIC_METHODS = frozenset(
    {
        "/auth.v1.AuthService/Authorize",
        "/auth.v1.AuthService/Token",
        "/auth.v1.AuthService/Logout",
    }
)

RATE_LIMIT_MESSAGE = "rate limit exceeded"


class LimitedError(ConnectError):
    """RESOURCE_EXHAUSTED from the rate limiter; carries what ``Retry-After`` must say."""

    def __init__(self, decision: Decision) -> None:
        retry_info = error_details_pb2.RetryInfo()
        retry_info.retry_delay.FromMicroseconds(decision.retry_after)
        error_info = error_details_pb2.ErrorInfo(
            reason=ratelimit.REASON, domain=ratelimit.DOMAIN, metadata={"rule": decision.rule, "key": decision.key}
        )
        super().__init__(
            Code.RESOURCE_EXHAUSTED, RATE_LIMIT_MESSAGE, details=[error_detail(retry_info), error_detail(error_info)]
        )
        self.retry_after_seconds = decision.retry_after_seconds


@dataclass(frozen=True, slots=True)
class PreAuth:
    """Outcome of the pre-auth stage."""

    client_ip: str
    rejection: LimitedError | None = None


# Hand-offs between the layers one HTTP request passes, so that each stage runs once. Both
# are consumed by the layer they are meant for: a value never outlives its request, even
# if a context were reused.
#   _pre_auth: set by the ASGI middleware in front of the cookie rewrite, taken by admit().
#   _handoff:  set by the REST router after it admitted a request, taken by the Gate of
#              the Connect call the router makes for it.
_pre_auth: ContextVar[PreAuth | None] = ContextVar("rpc_pre_auth", default=None)
_handoff: ContextVar[bool] = ContextVar("rpc_admitted_handoff", default=False)


def reset_admission_state() -> None:
    _pre_auth.set(None)
    _handoff.set(False)


def remember_pre_auth(outcome: PreAuth) -> None:
    _pre_auth.set(outcome)


def hand_off_admitted(admitted: bool) -> None:
    """Tell the Gate of the Connect call made next in this request that it is admitted."""
    _handoff.set(admitted)


def take_admitted_handoff() -> bool:
    admitted = _handoff.get()
    _handoff.set(False)
    return admitted


@dataclass(frozen=True, slots=True)
class Admission:
    provider: OIDCProvider | None = None
    limiter: Limiter | None = None
    timeouts: Timeouts = field(default_factory=Timeouts)
    drain: Drain = field(default_factory=Drain)
    # apis.rateLimit.trustedProxies, also when the limiter is disabled or has no rules.
    # The default trusts nobody.
    proxies: ratelimit.TrustedProxies = field(default_factory=lambda: ratelimit.TrustedProxies((), private=False))

    def client_ip(self, peer: str, forwarded_for: Sequence[str]) -> str:
        """The client a connection from ``peer`` speaks for (X-Forwarded-For from trusted peers).

        The one caller address the server uses: bucket keys and the ``ip`` field of the
        log line on both ports. No other header is read.
        """
        if self.limiter is None:
            return self.proxies.client_ip(peer, forwarded_for)
        return self.limiter.client_ip(peer, forwarded_for)

    async def pre_auth(self, method: str, peer: str, forwarded_for: Sequence[str]) -> PreAuth:
        """The ``ip`` rules, before credentials are looked at.

        Does not raise: the caller decides how a rejection reaches the client, so that a
        middleware can run this stage and still let the protocol layer answer.
        """
        client_ip = self.client_ip(peer, forwarded_for)
        if self.limiter is not None:
            decision = await self.limiter.allow(Stage.PRE_AUTH, method, client_ip, None)
            if decision is not None:
                return PreAuth(client_ip, LimitedError(decision))
        return PreAuth(client_ip)

    def refuse_when_draining(self) -> None:
        if self.drain.started:
            raise ConnectError(Code.UNAVAILABLE, DRAINING_MESSAGE)

    async def authenticate(self, method: str, authorization: str) -> str | None:
        """The subject a call runs as (None for a public RPC); raises ConnectError."""
        if method in PUBLIC_METHODS:
            return None
        provider = self.provider
        if provider is None:
            return GUEST_SUBJECT
        if not authorization.startswith("Bearer "):
            raise ConnectError(Code.UNAUTHENTICATED, "missing authorization header")
        token = authorization[7:]
        try:
            claims = validated_claims(token) or await provider.validate_token(token)
            inject(user_id=claims.sub, client_id=provider.client_id)
            # Valid token; now the DSN claim rules. After validation, so an
            # expired token is always 401, never 403.
            provider.authorize(claims)
        except AccessDeniedError as exc:
            raise ConnectError(Code.PERMISSION_DENIED, str(exc)) from exc
        except ValueError as exc:
            raise ConnectError(Code.UNAUTHENTICATED, f"invalid token: {exc}") from exc
        except Exception as exc:
            raise ConnectError(Code.INTERNAL, f"validate token: {exc}") from exc
        remember_validated(token, claims)
        subject: str = claims.sub
        return subject

    async def limit_subject(self, method: str, subject: str | None, client_ip: str) -> None:
        """The ``subject`` rules, after authentication. Raises LimitedError.

        A call without an authenticated subject (guest mode, a public RPC) is limited by
        its client IP here, and the error then says ``key: ip``.
        """
        if self.limiter is None:
            return
        authenticated = subject if self.provider is not None else None
        decision = await self.limiter.allow(Stage.POST_AUTH, method, client_ip, authenticated)
        if decision is not None:
            raise LimitedError(decision)

    async def admit(self, method: str, authorization: str, peer: str, forwarded_for: Sequence[str]) -> None:
        """The whole HTTP-port sequence for one request: sets the subject, or raises.

        rate limit (ip rules) -> authentication -> rate limit (subject rules)
        """
        set_subject(None)
        # The ip rules already ran when the middleware in front of the cookie rewrite is
        # installed; its outcome is taken, not read, so it is used for this request only.
        outcome = _pre_auth.get()
        _pre_auth.set(None)
        if outcome is None:
            outcome = await self.pre_auth(method, peer, forwarded_for)
        if outcome.rejection is not None:
            raise outcome.rejection
        self.refuse_when_draining()
        subject = await self.authenticate(method, authorization)
        await self.limit_subject(method, subject, outcome.client_ip)
        set_subject(subject)
