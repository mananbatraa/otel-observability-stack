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

## Run 2 - Dec 7, 4:40 PM

Done:
- Tail sampling in the collector: `traces` pipeline feeds spanmetrics +
  servicegraph with 100% of spans and a `forward/sampling` connector;
  `traces/sampled` runs `tail_sampling` (errors, >300ms, baggage
  `debug.force_sample=true`, `TAIL_SAMPLING_PERCENT` baseline, default 10)
  and exports to Tempo. Services copy the baggage flag onto server spans.
  Chart: `collector.tailSamplingPercent`, refuses `collector.replicas > 1`.
- Telemetry pipeline dashboard: tail-sampling row (share stored, kept vs
  dropped, kept by policy, in-memory / dropped early). New alert
  `OTelCollectorTailSamplingDroppedEarly` + promtool tests + runbook.
- Service overview: RED panels exclude `/admin/*` (configcheck enforces),
  service-graph edge rate over a fixed 2m window, Tempo service-map node
  graph panel.
- `BenchmarkInstrumentationOverhead` (no-op vs SDK with discarding
  exporters) + README table; CI runs all benchmarks once (`-benchtime 1x`).
- Smoke test force-samples its checkout, checks an unforced 502 trace is
  kept and the sampler metrics exist.

Test status: 46 Go tests (53 with subtests) pass with `-race`; 6
configcheck tests; 12 promtool test groups; smoke 21 checks pass against
the local compose stack; golangci-lint 2.15 0 issues; helm lint --strict
clean; `otelcol validate` passes.

Measured: Tempo stores ~9% of spans at default load; overhead +123 µs per
checkout (8 spans, 3 services), +75 µs per product list.

Local notes: helm and golangci-lint were `go install`ed into ~/go/bin.
Tail-sampling metric names in collector 0.141:
`otelcol_processor_tail_sampling_{global_,}count_traces_sampled_total`,
`..._sampling_traces_on_memory`, `..._sampling_trace_dropped_too_early_total`.

## Next steps

1. kind-based CI job: install the chart with kube-prometheus-stack, Tempo,
   Loki and check the PrometheusRules load and dashboards appear.
2. Grafana alert list on the overview dashboard; Loki ruler alert for
   error-log bursts (LogQL), routed to Alertmanager.
3. Final polish: README read-through, refresh screenshots (overview with
   the service map), CI badge check.
