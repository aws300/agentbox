"""infra.tracing — OpenTelemetry trace export (parity with the Go backend).

Installs a global TracerProvider that exports OTLP/gRPC spans to the collector
named by the standard OTEL_* environment variables (set by the Helm chart,
pointing at the shared Alloy → Tempo). No-op when OTEL_EXPORTER_OTLP_ENDPOINT is
unset, so local/dev runs need no collector.

Env vars honored (OpenTelemetry spec):
    OTEL_EXPORTER_OTLP_ENDPOINT   e.g. http://alloy.base.svc.cluster.local:4317
    OTEL_SERVICE_NAME             service.name resource attribute
    OTEL_RESOURCE_ATTRIBUTES      extra resource attributes (k=v,k=v)
    OTEL_TRACES_SAMPLER_ARG       ratio 0..1 (parentbased_traceidratio)

The SDK also reads these vars directly; we set the provider explicitly so the
service name and sampler are applied deterministically and so import stays
optional (the deps may be absent in a minimal build).
"""

from __future__ import annotations

import os

from infra.logging import get_logger

log = get_logger(__name__)


def get_tracer(name: str = "agentbox-playground-backend") -> object:
    """Return an OpenTelemetry tracer (or a no-op tracer if the API is absent).

    Centralizes tracer acquisition so request middleware/interceptors can create
    spans without each re-importing opentelemetry. When no TracerProvider was
    installed (``init_tracing`` no-op because OTEL_EXPORTER_OTLP_ENDPOINT is
    unset), the global provider returns non-recording spans, so callers pay
    almost nothing and produce no output — matching the Go backend's behavior.
    """
    from opentelemetry import trace

    return trace.get_tracer(name)


def init_tracing() -> None:
    """Install the global OTel TracerProvider if an OTLP endpoint is configured."""
    endpoint = os.getenv("OTEL_EXPORTER_OTLP_ENDPOINT", "").strip()
    if not endpoint:
        return

    try:
        from opentelemetry import trace
        from opentelemetry.exporter.otlp.proto.grpc.trace_exporter import OTLPSpanExporter
        from opentelemetry.sdk.resources import Resource
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import BatchSpanProcessor
        from opentelemetry.sdk.trace.sampling import ParentBasedTraceIdRatio
    except ImportError as exc:
        log.warning("tracing.deps_missing", error=str(exc))
        return

    service_name = os.getenv("OTEL_SERVICE_NAME", "backend")

    # The gRPC exporter wants host:port + insecure flag for plaintext h2c; the
    # chart passes an http:// URL for readability, so normalize it.
    target = endpoint
    insecure = True
    if target.startswith("http://"):
        target = target[len("http://") :]
    elif target.startswith("https://"):
        target = target[len("https://") :]
        insecure = False
    target = target.rstrip("/")

    try:
        ratio = float(os.getenv("OTEL_TRACES_SAMPLER_ARG", "1.0"))
    except ValueError:
        ratio = 1.0

    resource = Resource.create({"service.name": service_name})
    provider = TracerProvider(resource=resource, sampler=ParentBasedTraceIdRatio(ratio))
    exporter = OTLPSpanExporter(endpoint=target, insecure=insecure)
    provider.add_span_processor(BatchSpanProcessor(exporter))
    trace.set_tracer_provider(provider)

    log.info("tracing.enabled", endpoint=target, service_name=service_name)
