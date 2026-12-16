# Observability

The chart adds no observability pods. It wires agentbox into whatever stack the cluster runs.

| Signal | What the chart does | Values |
|---|---|---|
| Metrics | The backend serves Prometheus metrics on `:9090/metrics`. The pod gets `prometheus.io/scrape`, `prometheus.io/port` and `prometheus.io/path` annotations, which a Prometheus with annotation-based discovery (or the OpenTelemetry Collector's Prometheus receiver) picks up. The `metrics` port is also on the Service for a ServiceMonitor you write yourself. | `agentbox.observability.metrics` |
| Traces | With an OTLP endpoint set, the backend exports spans over OTLP/gRPC with the standard `OTEL_*` variables (`service.name=agentbox`). | `agentbox.observability.traces.otlpEndpoint`, `samplingRatio` |
| Logs | Nothing to configure: the backend writes JSON lines to stdout. Collect them with the cluster's log agent (Fluent Bit, the CloudWatch agent, ...). Logs never contain tokens, tickets or presigned URLs. | |
| Dashboard | `dashboards/agentbox.json` in a ConfigMap labelled `grafana_dashboard: "1"`, the default label of the Grafana dashboard sidecar in kube-prometheus-stack. | `agentbox.observability.dashboards` |

## The dashboard

The dashboard expects three Grafana datasources with the uids `PROMETHEUS`, `LOKI` and `TEMPO`.
Its log panels query Loki streams with the labels `job="apps"`, `service_name="agentbox"` and
`container="agentbox"`, and its metric panels filter on `namespace="agentbox"`: it assumes the
release runs in a namespace named `agentbox`. If your labels or uids differ, edit
`dashboards/agentbox.json` (or import it and adjust it in Grafana) before turning
`dashboards.enabled` on. It is off by default for that reason.
