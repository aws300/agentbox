"""The client IP a caller cannot forge (contracts/rate-limiting.md section 4, docs/client-ip.md).

One address is used for bucket keys and for the ``ip`` field of the log line. It is the
connection's peer unless the peer is in ``apis.rateLimit.trustedProxies``; no header a caller
sends changes it otherwise.
"""

from __future__ import annotations

import asyncio
from typing import Any

import pytest
import structlog

from app.server.admission import Admission
from app.server.middleware import AccessLogMiddleware
from infra.config import ApisConfig
from infra.ratelimit import Limiter, RateLimitConfigError, TrustedProxies

FORGED = [
    (b"x-forwarded-for", b"1.2.3.4"),
    (b"x-real-ip", b"1.2.3.5"),
    (b"true-client-ip", b"1.2.3.6"),
    (b"cloudfront-viewer-address", b"1.2.3.7:4711"),
    (b"forwarded", b"for=1.2.3.8"),
    (b"x-envoy-external-address", b"1.2.3.9"),
    (b"x-client-ip", b"1.2.3.10"),
]


def _logged_ip(admission: Admission | None, peer: str, headers: list[tuple[bytes, bytes]]) -> object:
    async def app(scope: dict[str, Any], receive: Any, send: Any) -> None:
        await send({"type": "http.response.start", "status": 200, "headers": []})

    async def receive() -> dict[str, Any]:
        return {"type": "http.request"}

    async def send(message: dict[str, Any]) -> None:
        return None

    scope = {"type": "http", "method": "GET", "path": "/v1/scenarios", "headers": headers, "client": (peer, 40000)}
    with structlog.testing.capture_logs() as logs:
        asyncio.run(AccessLogMiddleware(app, admission)(scope, receive, send))
    (line,) = [entry for entry in logs if entry.get("event") == "GET"]
    return line["ip"]


@pytest.mark.parametrize(
    ("rate_limit", "peer", "want"),
    [
        (None, "198.51.100.9", "198.51.100.9"),
        # The default trusts nobody, a private peer included.
        (None, "10.0.3.4", "10.0.3.4"),
        ({"trustedProxies": ["none"]}, "10.0.3.4", "10.0.3.4"),
        # Proxies are configured, the caller is not one of them.
        ({"trustedProxies": ["10.0.0.0/8"]}, "198.51.100.9", "198.51.100.9"),
        ({"trustedProxies": ["private"]}, "2001:db8::9", "2001:db8::9"),
    ],
)
def test_forged_headers_do_not_change_the_logged_ip(rate_limit: object, peer: str, want: str) -> None:
    admission = Admission(proxies=ApisConfig(rateLimit=rate_limit).trusted_proxies())
    assert _logged_ip(admission, peer, FORGED) == want
    assert admission.client_ip(peer, ["1.2.3.4"]) == want


def test_without_an_admission_the_logged_ip_is_the_peer() -> None:
    assert _logged_ip(None, "10.0.3.4", FORGED) == "10.0.3.4"


@pytest.mark.parametrize(
    ("forwarded", "want"),
    [
        ([b"1.2.3.4, 203.0.113.77"], "203.0.113.77"),
        ([b"1.2.3.4, 203.0.113.77, 10.0.0.5"], "203.0.113.77"),
        # The header sent as several lines is one list.
        ([b"1.2.3.4", b"9.9.9.9", b"203.0.113.77, 10.0.0.5"], "203.0.113.77"),
        ([b"1.2.3.4, 2001:db8::7"], "2001:db8::7"),
        ([b"1.2.3.4, unknown, 10.0.0.5"], "10.0.0.5"),
        ([], "10.0.3.4"),
    ],
)
def test_behind_a_trusted_proxy_the_ip_is_read_from_the_right(forwarded: list[bytes], want: str) -> None:
    # `disabled: true` is the chart default: the list applies although nothing is limited.
    apis = ApisConfig(rateLimit={"disabled": True, "default": {"rate": "bogus"}, "trustedProxies": ["10.0.0.0/8"]})
    assert apis.rate_limiter() is None
    admission = Admission(proxies=apis.trusted_proxies())
    headers = [(b"x-forwarded-for", value) for value in forwarded] + [(b"x-real-ip", b"1.2.3.5")]
    assert _logged_ip(admission, "10.0.3.4", headers) == want


def test_the_limiter_and_the_log_agree() -> None:
    raw = {"default": {"rate": "10/s"}, "trustedProxies": ["10.0.0.0/8"]}
    limiter = Limiter.parse(raw)
    assert limiter is not None
    admission = Admission(limiter=limiter, proxies=TrustedProxies.parse_block(raw))
    assert admission.client_ip("10.0.3.4", ["1.2.3.4, 203.0.113.77"]) == "203.0.113.77"
    assert limiter.client_ip("10.0.3.4", ["1.2.3.4, 203.0.113.77"]) == "203.0.113.77"


@pytest.mark.parametrize(
    "raw", [{"disabled": True, "trustedProxies": ["gateway.internal"]}, {"trustedProxies": "private"}]
)
def test_trusted_proxies_are_validated_although_nothing_is_limited(raw: object) -> None:
    with pytest.raises(RateLimitConfigError):
        Limiter.parse(raw)
    with pytest.raises(RateLimitConfigError):
        ApisConfig(rateLimit=raw).trusted_proxies()
