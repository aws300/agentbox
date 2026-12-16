"""Rate limiting from ``apis.rateLimit`` (contracts/rate-limiting.md).

One ``Limiter`` is shared by the HTTP port and the gRPC port, so a caller has one budget
whatever protocol it speaks. It knows nothing about transports: the callers hand it the
RPC's full method, the connection's peer address, the forwarded-for header lines and, after
authentication, the subject, and act on the ``Decision``.

The arithmetic (``take``) is pinned by contracts/ratelimit/gcra_cases.json and is the same
function contracts/ratelimit/gcra.lua runs inside Redis.
"""

from __future__ import annotations

import asyncio
import ipaddress
import time
from collections.abc import Awaitable, Callable, Mapping, Sequence
from dataclasses import dataclass
from enum import Enum
from pathlib import Path
from typing import Any, Protocol, cast

from prometheus_client import Counter

from infra.logging import get_logger
from infra.shutdown import parse_go_duration
from infra.timeouts import match_parts, specificity

log = get_logger(__name__)

REASON = "RATE_LIMIT_EXCEEDED"
DOMAIN = "ratelimit"
KEY_SUBJECT = "subject"
KEY_IP = "ip"

# The script every backend loads byte for byte; tests/test_storage_contract.py compares it
# with contracts/ratelimit/gcra.lua.
REDIS_SCRIPT_PATH = Path(__file__).with_name("gcra.lua")

_MICROS = 1_000_000
_PERIODS = {
    "s": _MICROS,
    "sec": _MICROS,
    "second": _MICROS,
    "m": 60 * _MICROS,
    "min": 60 * _MICROS,
    "minute": 60 * _MICROS,
    "h": 3600 * _MICROS,
    "hour": 3600 * _MICROS,
    "d": 86400 * _MICROS,
    "day": 86400 * _MICROS,
}
# A bucket that would take longer than this to refill is a configuration mistake.
_MAX_TOLERANCE = 10 * 365 * 86400 * _MICROS
_REDIS_TIMEOUT_SECONDS = 0.2
_SWEEP_INTERVAL = 60 * _MICROS
_NEVER_LIMITED = ("/grpc.health.v1.Health/*", "/healthz", "/readyz", "/favicon.ico")

_requests_total = Counter(
    "ratelimit_requests_total",
    "Requests checked by the rate limiter, by rule, bucket key kind (subject or ip) and result.",
    ["rule", "key", "result"],
)
_store_errors_total = Counter(
    "ratelimit_store_errors_total",
    "Rate limit checks that fell back to the in-memory store because the shared store failed.",
)


class RateLimitConfigError(ValueError):
    """``apis.rateLimit`` cannot be used; the process must not start."""


# ── The bucket ────────────────────────────────────────────────────────────────


def take(tat: int | None, now: int, interval: int, burst: int, n: int) -> tuple[bool, int, int, int, int]:
    """One GCRA step, all times in microseconds.

    ``tat`` is the stored value (None: no key, a full bucket). Returns ``(allowed,
    new_tat, remaining, retry_after, reset_after)``. A denied step consumes nothing; its
    ``new_tat`` differs from a stored ``tat`` only when the clock stepped back and the
    value was corrected.
    """
    tolerance = interval * burst
    current = now if tat is None or tat < now else tat
    if current > now + tolerance:
        current = now + tolerance
    following = current + interval * n
    if following - now > tolerance:
        return False, current, (tolerance - (current - now)) // interval, following - tolerance - now, current - now
    return True, following, (tolerance - (following - now)) // interval, 0, following - now


@dataclass(frozen=True, slots=True)
class Limit:
    """``interval`` microseconds per token, ``burst`` tokens at most."""

    interval: int
    burst: int


def parse_limit(rate: object, burst: object, where: str) -> Limit:
    if not isinstance(rate, str) or "/" not in rate:
        raise RateLimitConfigError(f"{where}: rate {rate!r}: want <count>/<period>, for example 10/s")
    count_text, _, period_text = rate.strip().partition("/")
    count_text, period_text = count_text.strip(), period_text.strip()
    if not (count_text.isascii() and count_text.isdigit()) or int(count_text) <= 0:
        raise RateLimitConfigError(f"{where}: rate {rate!r}: count must be a positive integer")
    count = int(count_text)
    period = _PERIODS.get(period_text)
    if period is None:
        seconds = parse_go_duration(period_text)
        if seconds is None or seconds <= 0:
            raise RateLimitConfigError(f"{where}: rate {rate!r}: period must be s, m, h, d or a duration such as 10s")
        period = round(seconds * _MICROS)
    if burst is None:
        burst = 0
    if isinstance(burst, bool) or not isinstance(burst, int):
        raise RateLimitConfigError(f"{where}: burst {burst!r} must be an integer")
    if burst < 0:
        raise RateLimitConfigError(f"{where}: burst {burst} must not be negative")
    if period // count < 1:
        raise RateLimitConfigError(f"{where}: rate {rate!r} is more than one request per microsecond")
    limit = Limit(interval=period // count, burst=burst or count)
    if limit.burst > _MAX_TOLERANCE // limit.interval:
        raise RateLimitConfigError(
            f"{where}: rate {rate!r} with burst {limit.burst}: the bucket would take more than ten years to refill"
        )
    return limit


@dataclass(frozen=True, slots=True)
class Result:
    allowed: bool
    retry_after: int  # microseconds


class Store(Protocol):
    async def take(self, key: str, limit: Limit) -> Result: ...


class MemoryStore:
    """Buckets in process memory: the default, and the fallback when Redis fails."""

    def __init__(self, now: Callable[[], int] | None = None) -> None:
        started_wall, started = time.time_ns(), time.monotonic_ns()
        # Wall-clock microseconds that never step: anchored once, advanced monotonically.
        self._now = now or (lambda: (started_wall + time.monotonic_ns() - started) // 1000)
        self._tat: dict[str, int] = {}
        self._last_sweep = 0

    def stored(self, key: str) -> int | None:
        return self._tat.get(key)

    def take_sync(self, key: str, limit: Limit, n: int = 1) -> tuple[bool, int, int, int]:
        """``(allowed, remaining, retry_after, reset_after)``; never awaits, so it is atomic."""
        now = self._now()
        if now - self._last_sweep > _SWEEP_INTERVAL:
            self._tat = {name: tat for name, tat in self._tat.items() if tat > now}
            self._last_sweep = now
        stored = self._tat.get(key)
        allowed, tat, remaining, retry_after, reset_after = take(stored, now, limit.interval, limit.burst, n)
        if allowed or (stored is not None and tat != stored):
            self._tat[key] = tat
        return allowed, remaining, retry_after, reset_after

    async def take(self, key: str, limit: Limit) -> Result:
        allowed, _, retry_after, _ = self.take_sync(key, limit)
        return Result(allowed, retry_after)


class _RedisScript(Protocol):
    def __call__(self, keys: Sequence[str], args: Sequence[int]) -> Awaitable[Any]: ...


class RedisStore:
    """Buckets in Redis, shared by every replica of every backend language.

    One check is one execution of contracts/ratelimit/gcra.lua, loaded verbatim.
    """

    def __init__(self, client: Any, script: _RedisScript) -> None:
        self._client = client
        self._script = script

    @classmethod
    async def connect(cls, dsn: str) -> RedisStore:
        """Connect and register the script. Raises when Redis cannot be reached."""
        import redis.asyncio as redis_asyncio

        client = redis_asyncio.Redis.from_url(dsn, socket_connect_timeout=5.0, socket_timeout=5.0)
        try:
            await client.ping()
            # Loading it now also proves the server accepts the script.
            await client.script_load(REDIS_SCRIPT_PATH.read_text(encoding="utf-8"))
        except BaseException:
            await client.aclose()
            raise
        script = cast(_RedisScript, client.register_script(REDIS_SCRIPT_PATH.read_text(encoding="utf-8")))
        return cls(client, script)

    async def take(self, key: str, limit: Limit) -> Result:
        return await self.take_n(key, limit, 1)

    async def take_n(self, key: str, limit: Limit, n: int) -> Result:
        reply = await asyncio.wait_for(
            self._script(keys=[key], args=[limit.interval, limit.burst, n]), _REDIS_TIMEOUT_SECONDS
        )
        allowed, _, retry_after, _ = (int(value) for value in reply)
        return Result(bool(allowed), retry_after)

    async def raw(self, key: str, limit: Limit, n: int) -> tuple[bool, int, int, int]:
        """The script's four results as they are; used by the tests of the script."""
        reply = await self._script(keys=[key], args=[limit.interval, limit.burst, n])
        allowed, remaining, retry_after, reset_after = (int(value) for value in reply)
        return bool(allowed), remaining, retry_after, reset_after

    async def ping(self) -> None:
        await self._client.ping()

    async def close(self) -> None:
        await self._client.aclose()


# ── Client address ────────────────────────────────────────────────────────────

type _Address = ipaddress.IPv4Address | ipaddress.IPv6Address
type _Network = ipaddress.IPv4Network | ipaddress.IPv6Network

_PRIVATE: tuple[_Network, ...] = tuple(
    ipaddress.ip_network(network)
    for network in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7")
)


def parse_host(text: str) -> _Address | None:
    """The address in ``1.2.3.4``, ``1.2.3.4:80``, ``::1``, ``[::1]`` or ``[::1]:80``.

    An IPv4-mapped IPv6 address is the IPv4 address; a zone is dropped.
    """
    text = text.strip()
    candidates = [text]
    if text.startswith("["):
        candidates.append(text[1:].partition("]")[0])
    elif text.count(":") == 1:
        candidates.append(text.partition(":")[0])
    for candidate in candidates:
        try:
            address = ipaddress.ip_address(candidate.partition("%")[0])
        except ValueError:
            continue
        if isinstance(address, ipaddress.IPv6Address) and address.ipv4_mapped is not None:
            return address.ipv4_mapped
        return address
    return None


def parse_grpc_peer(peer: str) -> str:
    """The host of a grpc ``context.peer()`` such as ``ipv4:127.0.0.1:5000`` or ``ipv6:%5B::1%5D:5000``."""
    scheme, _, rest = peer.partition(":")
    if scheme in {"ipv4", "ipv6"}:
        return rest.replace("%5B", "[").replace("%5D", "]").replace("%5b", "[").replace("%5d", "]")
    return peer


class TrustedProxies:
    """The peers whose X-Forwarded-For is believed."""

    def __init__(self, networks: Sequence[_Network], private: bool) -> None:
        self._networks = tuple(networks)
        self._private = private

    @classmethod
    def parse(cls, entries: object) -> TrustedProxies:
        if entries is None:
            entries = []
        if not isinstance(entries, list):
            raise RateLimitConfigError("apis.rateLimit: trustedProxies must be a list")
        networks: list[_Network] = []
        private = none = False
        for entry in entries:
            text = str(entry).strip()
            if not text:
                continue
            if text.lower() == "private":
                private = True
            elif text.lower() == "none":
                none = True
            else:
                try:
                    networks.append(ipaddress.ip_network(text, strict=False))
                except ValueError as exc:
                    raise RateLimitConfigError(
                        f'apis.rateLimit: trusted proxy {text!r} is not an address, a CIDR, "private" or "none"'
                    ) from exc
        if none and (private or networks):
            raise RateLimitConfigError('apis.rateLimit: trustedProxies: "none" cannot be combined with other entries')
        return cls(networks, private)

    @classmethod
    def parse_block(cls, raw: object) -> TrustedProxies:
        """From the YAML value of ``apis.rateLimit``, whatever else the block says."""
        if raw is None:
            return cls((), private=False)
        if not isinstance(raw, Mapping):
            raise RateLimitConfigError("apis.rateLimit must be a mapping")
        return cls.parse(raw.get("trustedProxies"))

    def contains(self, address: _Address) -> bool:
        if self._private and (
            address.is_loopback or address.is_link_local or any(address in network for network in _PRIVATE)
        ):
            return True
        return any(address in network for network in self._networks)

    def client_ip(self, peer: str, forwarded_for: Sequence[str]) -> str:
        """The client of a connection from ``peer`` carrying these X-Forwarded-For lines."""
        peer_address = parse_host(peer)
        if peer_address is None:
            return peer
        if not self.contains(peer_address):
            return str(peer_address)
        client = peer_address
        # From the right: the entries nearest to us were appended by proxies we trust; the
        # first one that is not a trusted proxy is the client. Anything left of it was
        # supplied by the client itself.
        for line in reversed(forwarded_for):
            for entry in reversed(line.split(",")):
                hop = parse_host(entry)
                if hop is None:
                    return str(client)
                client = hop
                if not self.contains(hop):
                    return str(client)
        return str(client)


# ── Rules ─────────────────────────────────────────────────────────────────────


class Stage(Enum):
    PRE_AUTH = KEY_IP
    POST_AUTH = KEY_SUBJECT


@dataclass(frozen=True, slots=True)
class _Rule:
    name: str  # the rule's match, or "default"
    exact: str
    tree: str
    key: str
    per_method: bool
    unlimited: bool
    limit: Limit | None


@dataclass(frozen=True, slots=True)
class Decision:
    """A request that is over its limit."""

    rule: str
    key: str  # what the bucket belongs to: "subject" or "ip"
    retry_after: int  # microseconds until the request would be allowed

    @property
    def retry_after_seconds(self) -> int:
        """The Retry-After value: whole seconds, rounded up, at least 1."""
        return max(1, -(-self.retry_after // _MICROS))


def _compile(raw: Mapping[str, Any], name: str, where: str) -> _Rule:
    exact, tree = ("", "") if name == "default" else match_parts(name, where, RateLimitConfigError)
    key = str(raw.get("key") or KEY_SUBJECT).lower()
    if key not in {KEY_SUBJECT, KEY_IP}:
        raise RateLimitConfigError(f'{where}: key {raw.get("key")!r} is not "subject" or "ip"')
    unlimited = raw.get("unlimited") is True
    limit: Limit | None = None
    if not unlimited:
        if not raw.get("rate"):
            raise RateLimitConfigError(f"{where} needs a rate or unlimited: true")
        limit = parse_limit(raw.get("rate"), raw.get("burst"), where)
    return _Rule(name, exact, tree, key, raw.get("perMethod") is True, unlimited, limit)


class Limiter:
    def __init__(
        self,
        rules: Sequence[_Rule],
        default: _Rule | None,
        proxies: TrustedProxies,
        ipv6_prefix: int,
        key_prefix: str,
        store: Store | None = None,
    ) -> None:
        self._rules = tuple(rules)
        self._default = default
        self._proxies = proxies
        self._ipv6_prefix = ipv6_prefix
        self._key_prefix = key_prefix
        self._memory = MemoryStore()
        self._store: Store = store or self._memory
        self._last_warning = 0.0

    @classmethod
    def parse(cls, raw: object, store: Store | None = None) -> Limiter | None:
        """Build from the YAML value of ``apis.rateLimit``; None means nothing is limited.

        Raises RateLimitConfigError for a configuration the contract calls invalid.
        """
        if raw is None:
            return None
        if not isinstance(raw, Mapping):
            raise RateLimitConfigError("apis.rateLimit must be a mapping")
        config: Mapping[str, Any] = raw
        raw_default, raw_rules = config.get("default"), config.get("rules") or []
        # Before the "nothing is limited" answers: the list also decides the client IP
        # the server logs, so it is validated whether or not anything is limited.
        proxies = TrustedProxies.parse(config.get("trustedProxies"))
        if config.get("disabled") is True or (raw_default is None and not raw_rules):
            return None
        if not isinstance(raw_rules, list):
            raise RateLimitConfigError("apis.rateLimit: rules must be a list")
        ipv6_prefix = config.get("ipv6Prefix") or 64
        if isinstance(ipv6_prefix, bool) or not isinstance(ipv6_prefix, int) or not 16 <= ipv6_prefix <= 128:
            raise RateLimitConfigError(f"apis.rateLimit: ipv6Prefix {ipv6_prefix!r} must be between 16 and 128")

        default: _Rule | None = None
        if raw_default is not None:
            if not isinstance(raw_default, Mapping):
                raise RateLimitConfigError("apis.rateLimit: default must be a mapping")
            if raw_default.get("match"):
                raise RateLimitConfigError("apis.rateLimit: default must not set match")
            default = _compile(raw_default, "default", "apis.rateLimit: default")
            if default.unlimited:
                default = None
        rules: list[_Rule] = []
        for index, rule in enumerate(raw_rules):
            where = f"apis.rateLimit: rules[{index}]"
            if not isinstance(rule, Mapping):
                raise RateLimitConfigError(f"{where} must be a mapping")
            match = rule.get("match")
            if not isinstance(match, str) or not match:
                raise RateLimitConfigError(f"{where} has no match")
            rules.append(_compile(rule, match, where))
        for path in _NEVER_LIMITED:
            rules.append(_compile({"unlimited": True}, path, path))
        return cls(rules, default, proxies, ipv6_prefix, str(config.get("keyPrefix") or "ratelimit"), store)

    def client_ip(self, peer: str, forwarded_for: Sequence[str]) -> str:
        return self._proxies.client_ip(peer, forwarded_for)

    def _match(self, stage: Stage, method: str) -> _Rule | None:
        best: _Rule | None = None
        best_score = -1
        if self._default is not None and self._default.key == stage.value:
            best, best_score = self._default, 0
        for rule in self._rules:
            # An unlimited rule is a candidate at both stages.
            if not rule.unlimited and rule.key != stage.value:
                continue
            score = specificity(rule.exact, rule.tree, method)
            if score > best_score:
                best, best_score = rule, score
        return None if best is None or best.unlimited else best

    def _ip_key(self, client_ip: str) -> str:
        address = parse_host(client_ip)
        if not isinstance(address, ipaddress.IPv6Address) or self._ipv6_prefix >= 128:
            return client_ip if address is None else str(address)
        return str(ipaddress.IPv6Network((address, self._ipv6_prefix), strict=False))

    def bucket_key(self, rule_name: str, kind: str, value: str, method: str | None, limit: Limit) -> str:
        suffix = f"|{method}" if method is not None else ""
        return f"{self._key_prefix}:{rule_name}|{kind}|{value}{suffix}#{limit.interval}:{limit.burst}"

    async def allow(self, stage: Stage, method: str, client_ip: str, subject: str | None) -> Decision | None:
        """Charge the request at ``stage``; a Decision means it is over its limit."""
        rule = self._match(stage, method)
        if rule is None or rule.limit is None:
            return None
        if stage is Stage.POST_AUTH and subject:
            kind, value = KEY_SUBJECT, f"u:{subject}"
        elif client_ip:
            kind, value = KEY_IP, self._ip_key(client_ip)
        else:
            return None
        key = self.bucket_key(rule.name, kind, value, method if rule.per_method else None, rule.limit)
        try:
            result = await self._store.take(key, rule.limit)
        except Exception as exc:
            # Neither fail open nor fail closed: the same rule, limited per process.
            self._store_failed(exc)
            result = await self._memory.take(key, rule.limit)
        if result.allowed:
            _requests_total.labels(rule.name, kind, "allowed").inc()
            return None
        _requests_total.labels(rule.name, kind, "limited").inc()
        return Decision(rule.name, kind, result.retry_after)

    def _store_failed(self, error: Exception) -> None:
        _store_errors_total.inc()
        now = time.monotonic()
        if now - self._last_warning >= 10.0:
            self._last_warning = now
            log.warning("ratelimit.store_failed", error=str(error) or type(error).__name__)
