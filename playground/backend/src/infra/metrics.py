"""app.metrics — Prometheus metrics definitions and HTTP server.

Mirrors the Go grpcmux metrics exposed by common-go:
  - grpc_server_started_total   (Counter)
  - grpc_server_handled_total   (Counter)
  - grpc_server_handling_seconds (Histogram)

The metrics HTTP server listens on metricsAddr (default :9090) and serves
the /metrics endpoint in OpenMetrics format, matching Go's promhttp behavior.
"""

import time

from prometheus_client import (
    Counter,
    Histogram,
    start_http_server,
)

from infra.config import split_addr
from infra.logging import get_logger

log = get_logger(__name__)

# ── Metric definitions ────────────────────────────────────────────────────────
# Names and labels match grpc-ecosystem/go-grpc-middleware/providers/prometheus
# so that Grafana dashboards and alerting rules work identically for both backends.

grpc_server_started_total = Counter(
    "grpc_server_started_total",
    "Total number of RPCs started on the server.",
    ["grpc_type", "grpc_service", "grpc_method"],
)

grpc_server_handled_total = Counter(
    "grpc_server_handled_total",
    "Total number of RPCs completed on the server, regardless of success or failure.",
    ["grpc_type", "grpc_service", "grpc_method", "grpc_code"],
)

grpc_server_handling_seconds = Histogram(
    "grpc_server_handling_seconds",
    "Histogram of response latency (seconds) of gRPC that had been application-level handled by the server.",
    ["grpc_type", "grpc_service", "grpc_method"],
    buckets=[0.001, 0.01, 0.1, 0.3, 0.6, 1, 3, 6, 9, 20, 30, 60, 90, 120],
)

# ── Helpers ───────────────────────────────────────────────────────────────────

UNARY = "unary"
SERVER_STREAM = "server_stream"
BIDI_STREAM = "bidi_stream"


def record_started(service: str, method: str, rpc_type: str = UNARY) -> float:
    """Record an RPC start. Returns the start timestamp for later use in record_handled."""
    grpc_server_started_total.labels(
        grpc_type=rpc_type,
        grpc_service=service,
        grpc_method=method,
    ).inc()
    return time.perf_counter()


def record_handled(service: str, method: str, code: str, start_time: float, rpc_type: str = UNARY) -> None:
    """Record an RPC completion with status code and latency."""
    elapsed = time.perf_counter() - start_time
    grpc_server_handled_total.labels(
        grpc_type=rpc_type,
        grpc_service=service,
        grpc_method=method,
        grpc_code=code,
    ).inc()
    grpc_server_handling_seconds.labels(
        grpc_type=rpc_type,
        grpc_service=service,
        grpc_method=method,
    ).observe(elapsed)


# ── HTTP server ───────────────────────────────────────────────────────────────


def start_metrics_server(addr: str) -> None:
    """Start the Prometheus metrics HTTP server in a daemon thread.

    addr: listen address in Go format, e.g. ":9090" or "[::]:9090".
    Serves GET /metrics (OpenMetrics / Prometheus exposition format).
    Mirrors Go's promhttp.HandlerFor(prometheus.DefaultGatherer, ...).
    """
    host, port = split_addr(addr)
    if host in {"", "::"}:
        try:
            # Dual-stack wildcard, like Go's ":9090"; a scrape over IPv6 must work too.
            start_http_server(port, addr="::")
        except OSError:
            # Host without IPv6.
            start_http_server(port, addr="0.0.0.0")
    else:
        start_http_server(port, addr=host)
    log.info("metrics.started", addr=addr, path="/metrics")
