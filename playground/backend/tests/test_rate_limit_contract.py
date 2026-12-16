"""Rate limiting and server-side deadlines (contracts/rate-limiting.md).

- rate-limit-cases.json and timeout-cases.json against the real server, both ports;
- their invalid_configs against the function the process parses its configuration with
  (tests/test_process.py starts a real process with one of each);
- ratelimit/gcra_cases.json against the in-memory bucket and, when TEST_REDIS_URI names a
  throwaway Redis, against contracts/ratelimit/gcra.lua loaded verbatim.
"""

from __future__ import annotations

import asyncio
import uuid
from pathlib import Path
from typing import Any

import pytest
import yaml

from contracts import REDIS_URI, by_name, load
from infra import ratelimit
from infra.config import load_config
from infra.ratelimit import Limit, Limiter, MemoryStore, RateLimitConfigError, RedisStore, Stage, TrustedProxies
from infra.timeouts import TimeoutConfigError, Timeouts

_LIMITS = load("rate-limit-cases.json")
_TIMEOUTS = load("timeout-cases.json")
_GCRA = load("ratelimit/gcra_cases.json")
_needs_redis = pytest.mark.skipif(not REDIS_URI, reason="TEST_REDIS_URI")


@pytest.mark.parametrize("case", _LIMITS["invalid_configs"], ids=lambda case: case["why"])
def test_invalid_rate_limit_config_is_refused(case: dict[str, Any], tmp_path: Path) -> None:
    with pytest.raises(RateLimitConfigError):
        Limiter.parse(case["config"])
    # ... and through the file the process reads, where it stops the start.
    path = tmp_path / "config.yaml"
    path.write_text(yaml.safe_dump({"apis": {"rateLimit": case["config"]}}))
    with pytest.raises(RateLimitConfigError):
        load_config(["-c", str(path)])


@pytest.mark.parametrize("case", _TIMEOUTS["invalid_configs"], ids=lambda case: case["why"])
def test_invalid_timeout_config_is_refused(case: dict[str, Any], tmp_path: Path) -> None:
    with pytest.raises(TimeoutConfigError):
        Timeouts.parse(case["config"])
    path = tmp_path / "config.yaml"
    path.write_text(yaml.safe_dump({"apis": {"timeouts": case["config"]}}))
    with pytest.raises(TimeoutConfigError):
        load_config(["-c", str(path)])


def test_unknown_configuration_keys_are_ignored(tmp_path: Path) -> None:
    """A newer chart can be rolled out before a newer image."""
    path = tmp_path / "config.yaml"
    path.write_text(
        yaml.safe_dump(
            {
                "apis": {"futureKey": {"a": 1}, "rateLimit": {"default": {"rate": "10/s"}, "futureKnob": True}},
                "playground": {"futureKey": "1s"},
                "dependencies": {"future": "dsn://x"},
                "futureSection": {"x": 1},
            }
        )
    )
    settings = load_config(["-c", str(path)])
    assert settings.apis.rate_limiter() is not None


def test_no_configuration_means_no_limit_and_no_deadline() -> None:
    assert Limiter.parse(None) is None
    assert Limiter.parse({}) is None
    assert Limiter.parse({"trustedProxies": ["private"]}) is None
    assert Limiter.parse({"disabled": True, "default": {"rate": "not looked at"}}) is None
    assert Timeouts.parse(None).timeout_for("/playground.v1.PlaygroundService/ListScenarios") is None


# ── The bucket ────────────────────────────────────────────────────────────────


@pytest.mark.parametrize("case", _GCRA["cases"], ids=by_name)
def test_gcra_cases_in_memory(case: dict[str, Any]) -> None:
    now = _GCRA["base_time"]
    store = MemoryStore(now=lambda: now)
    limit = Limit(case["interval"], case["burst"])
    for index, step in enumerate(case["steps"]):
        now = _GCRA["base_time"] + step["at"]
        allowed, remaining, retry_after, reset_after = store.take_sync("k", limit, step["n"])
        stored = store.stored("k")
        got = {
            "allowed": allowed,
            "remaining": remaining,
            "retry_after": retry_after,
            "reset_after": reset_after,
            "tat": None if stored is None else stored - _GCRA["base_time"],
        }
        want = {name: step[name] for name in got}
        assert got == want, f"{case['name']}[{index}]"


@pytest.mark.parametrize("case", _GCRA["cases"], ids=by_name)
def test_gcra_function_agrees_with_the_cases(case: dict[str, Any]) -> None:
    """``take`` as the pure function the contract names: tat in, new tat out."""
    tat: int | None = None
    for index, step in enumerate(case["steps"]):
        now = _GCRA["base_time"] + step["at"]
        allowed, new_tat, remaining, retry_after, reset_after = ratelimit.take(
            tat, now, case["interval"], case["burst"], step["n"]
        )
        if allowed or (tat is not None and new_tat != tat):
            tat = new_tat
        assert (allowed, remaining, retry_after, reset_after) == (
            step["allowed"],
            step["remaining"],
            step["retry_after"],
            step["reset_after"],
        ), f"{case['name']}[{index}]"
        assert (None if tat is None else tat - _GCRA["base_time"]) == step["tat"], f"{case['name']}[{index}]"


@_needs_redis
def test_redis_script_behaves_like_the_cases() -> None:
    """The Lua script on a real Redis.

    The script reads the server's clock, so the cases cannot be replayed with their fake
    one; what can be checked exactly is everything that does not depend on the time
    between two calls: the burst is granted, the next request is denied without consuming
    anything, the key expires, and one token refills after one interval.
    """

    async def run() -> None:
        store = await RedisStore.connect(REDIS_URI)
        try:
            key = f"py-test:{uuid.uuid4()}"
            limit = Limit(interval=300_000, burst=3)
            for remaining in (2, 1, 0):
                allowed, left, retry_after, reset_after = await store.raw(key, limit, 1)
                assert (allowed, left, retry_after) == (True, remaining, 0)
                assert 0 < reset_after <= limit.interval * limit.burst
            denied = [await store.raw(key, limit, 1) for _ in range(2)]
            for allowed, left, retry_after, reset_after in denied:
                assert (allowed, left) == (False, 0)
                assert 0 < retry_after <= limit.interval and retry_after <= reset_after
            # Nothing was consumed by the denials: after one interval exactly one token is back.
            await asyncio.sleep(limit.interval / 1_000_000 + 0.05)
            assert (await store.raw(key, limit, 1))[0] is True
            assert (await store.raw(key, limit, 1))[0] is False
            # More than the bucket holds is never allowed and creates no key.
            fresh = f"py-test:{uuid.uuid4()}"
            assert await store.raw(fresh, limit, 4) == (False, 3, limit.interval, 0)
            assert await store._client.exists(fresh) == 0
            # The key expires when the bucket is full again.
            ttl = await store._client.pttl(key)
            assert 0 < ttl <= limit.interval * limit.burst / 1000 + 1
        finally:
            await store.close()

    asyncio.run(run())


@_needs_redis
def test_buckets_in_redis_are_shared_and_keyed_as_the_contract_says() -> None:
    """Two limiters (two replicas) on one Redis share a budget; the key has the documented form."""

    async def run() -> None:
        prefix = f"py-test-{uuid.uuid4().hex[:8]}"
        config = {"default": {"rate": "2/h", "burst": 2}, "keyPrefix": prefix}
        first_store, second_store = await RedisStore.connect(REDIS_URI), await RedisStore.connect(REDIS_URI)
        try:
            first, second = Limiter.parse(config, first_store), Limiter.parse(config, second_store)
            assert first is not None and second is not None
            method = "/playground.v1.PlaygroundService/ListScenarios"
            assert await first.allow(Stage.POST_AUTH, method, "203.0.113.9", "alice") is None
            assert await second.allow(Stage.POST_AUTH, method, "203.0.113.9", "alice") is None
            decision = await first.allow(Stage.POST_AUTH, method, "203.0.113.9", "alice")
            assert decision is not None and (decision.rule, decision.key) == ("default", "subject")
            assert 1790 <= decision.retry_after_seconds <= 1800
            # 2/h is one token per 1 800 000 000 microseconds.
            assert await first_store._client.exists(f"{prefix}:default|subject|u:alice#1800000000:2") == 1
            # An anonymous caller is keyed by its address; IPv6 by its /64.
            assert await first.allow(Stage.POST_AUTH, method, "2001:db8:1:2::7", None) is None
            assert await first_store._client.exists(f"{prefix}:default|ip|2001:db8:1:2::/64#1800000000:2") == 1
        finally:
            await first_store.close()
            await second_store.close()

    asyncio.run(run())


def test_a_failing_store_falls_back_to_memory_neither_open_nor_closed() -> None:
    class Broken:
        async def take(self, key: str, limit: Limit) -> ratelimit.Result:
            raise ConnectionError("redis is gone")

    async def run() -> None:
        limiter = Limiter.parse({"default": {"rate": "2/h", "burst": 2}}, Broken())
        assert limiter is not None
        results = [await limiter.allow(Stage.POST_AUTH, "/x.Y/Z", "203.0.113.9", "alice") for _ in range(3)]
        assert results[0] is None and results[1] is None, "a store failure must not fail closed"
        assert results[2] is not None, "a store failure must not fail open"

    asyncio.run(run())


def test_bucket_keys() -> None:
    limiter = Limiter.parse({"default": {"rate": "1200/m", "burst": 300}})
    assert limiter is not None
    assert limiter.bucket_key("default", "subject", "u:alice", None, Limit(50000, 300)) == (
        "ratelimit:default|subject|u:alice#50000:300"
    )
    assert limiter.bucket_key("/auth.v1.AuthService/*", "ip", "203.0.113.9", None, Limit(500000, 60)) == (
        "ratelimit:/auth.v1.AuthService/*|ip|203.0.113.9#500000:60"
    )
    assert limiter._ip_key("2001:db8:1:2:ffff::9") == "2001:db8:1:2::/64"
    assert limiter._ip_key("::ffff:203.0.113.9") == "203.0.113.9"
    assert ratelimit.parse_limit("1200/m", 300, "t") == Limit(50000, 300)
    assert ratelimit.parse_limit("5/10s", None, "t") == Limit(2_000_000, 5)
    assert ratelimit.parse_limit("1/d", 0, "t") == Limit(86_400_000_000, 1)


@pytest.mark.parametrize(
    ("peer", "forwarded", "client"),
    [
        # Not from a trusted peer: the header is ignored.
        ("198.51.100.7", ["203.0.113.1"], "198.51.100.7"),
        # From the right; a client cannot change it by prepending entries.
        ("10.0.0.1", ["203.0.113.77, 198.51.100.1"], "198.51.100.1"),
        # Trusted proxies are skipped.
        ("10.0.0.1", ["198.51.100.3, 10.0.0.9"], "198.51.100.3"),
        # Every entry trusted: the leftmost one.
        ("10.0.0.1", ["10.0.0.3, 10.0.0.2"], "10.0.0.3"),
        # Several header lines are read in order; ports and brackets are accepted.
        ("10.0.0.1", ["203.0.113.5:4711", "[2001:db8::1]:443"], "2001:db8::1"),
        # An entry that is no address ends the walk at the last one read before it.
        ("10.0.0.1", ["garbage, 10.0.0.2"], "10.0.0.2"),
        ("10.0.0.1", ["garbage"], "10.0.0.1"),
        ("10.0.0.1", [], "10.0.0.1"),
        # private: loopback, RFC 1918, CGNAT, link-local, IPv6 unique-local.
        ("::1", ["203.0.113.5"], "203.0.113.5"),
        ("100.64.3.4", ["203.0.113.5"], "203.0.113.5"),
        ("169.254.1.1", ["203.0.113.5"], "203.0.113.5"),
        ("fd00::1", ["203.0.113.5"], "203.0.113.5"),
        ("::ffff:10.0.0.1", ["203.0.113.5"], "203.0.113.5"),
    ],
)
def test_client_ip_from_forwarded_for(peer: str, forwarded: list[str], client: str) -> None:
    assert TrustedProxies.parse(["private"]).client_ip(peer, forwarded) == client


def test_forwarded_for_is_ignored_without_trusted_proxies() -> None:
    assert TrustedProxies.parse(None).client_ip("10.0.0.1", ["203.0.113.5"]) == "10.0.0.1"
    assert TrustedProxies.parse(["none"]).client_ip("127.0.0.1", ["203.0.113.5"]) == "127.0.0.1"
    assert TrustedProxies.parse(["192.0.2.0/24"]).client_ip("192.0.2.200", ["203.0.113.5"]) == "203.0.113.5"
    assert ratelimit.parse_grpc_peer("ipv4:127.0.0.1:5000") == "127.0.0.1:5000"
    assert ratelimit.parse_host(ratelimit.parse_grpc_peer("ipv6:%5B::1%5D:5000")) == ratelimit.parse_host("::1")
