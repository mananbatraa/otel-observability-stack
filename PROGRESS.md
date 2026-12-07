# Progress

Handoff notes between build runs (Dec 7-8 2026 slot).

## Run 1 - Dec 7, 10:40 AM (first build)

Done:
- Go services `storefront`, `orders`, `catalog` and `loadgen` (Go 1.26,
  OTel Go SDK 1.48, otelhttp 0.73) with shared `internal/telemetry`
  (OTLP/gRPC traces + metrics + logs, W3C trace context + baggage, runtime
  metrics, slog fan-out to stdout JSON and OTLP), route-named spans and
  route-labelled metrics, fault injection, graceful shutdown.
- Collector (contrib 0.141.0) with spanmetrics + servicegraph connectors,
  Tempo 2.9, Loki 3.6 (native OTLP), Prometheus 3.5, Alertmanager 0.29,
  Grafana 12.1 with cross-linked datasources and three generated dashboards.
- SLO recording rules + multi-window burn-rate alerts (generated), symptom
  and pipeline alerts, promtool tests, runbooks.
- Helm chart `charts/otel-shop` and rendered `deploy/k8s/otel-shop.yaml`.
- CI: golangci-lint + race tests, config job (generated-file diff,
  configcheck, promtool, amtool, otelcol validate, helm lint, kubeconform
  with CRD schemas), image builds, compose smoke test.
- README with architecture diagram and screenshots.

Test status: 42 Go tests (49 with subtests) pass with `-race`; 5
configcheck tests pass; 10 promtool test groups pass; `scripts/smoke.sh`
passes against the local compose stack (17 checks); golangci-lint 0 issues;
helm lint and kubeconform clean (18 resources).

Local sandbox notes: `docker build` cannot download Go modules here, so
`scripts/build-local-images.sh` builds binaries locally and wraps them;
CI builds the real Dockerfile. Images were pulled via mirror.gcr.io.
Helm 3 and 4 render different trailing blank lines, so the sync script
strips blank lines before writing `deploy/k8s/otel-shop.yaml`.

## Next steps

1. Dashboards: exclude `/admin/*` from the error-ratio and request panels;
   service-graph panel is spiky (connector flush), use a longer rate window
   or a node-graph panel backed by Tempo's service map.
2. Tail sampling in the collector (keep all error and slow traces, sample
   the rest) and show its effect on volume.
3. kind-based CI job: install the chart with kube-prometheus-stack, Tempo,
   Loki and check the PrometheusRules load and dashboards appear.
4. Grafana alert list on the overview dashboard; Loki log-based alert
   (ruler) for error-log bursts.
5. Benchmark the instrumentation overhead (with vs `TELEMETRY_EXPORTER=none`)
   and record it in the README.
