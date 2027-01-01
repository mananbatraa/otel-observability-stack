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

## Run 3 - Dec 7, 10:40 PM

Done:
- Loki ruler (`deploy/loki/rules/shop-logs.rules.yml`, mounted at
  `/etc/loki/rules/fake`): `ShopErrorLogBurst` (ticket, >10 ERROR records
  per service in 5m, for 1m), `ShopHandlerPanic` (page, any recovered
  panic), recording rule `shop:log_records:rate1m` remote-written to
  Prometheus (`--web.enable-remote-write-receiver`). Alerts go to the same
  Alertmanager; the existing page->ticket inhibition means a panic page
  silences that service's error-burst ticket.
- Fault injection `panic_rate`; the recoverer now logs through the
  service's own logger (was the global slog default) with the exported
  `httpserver.PanicLogMessage`.
- `tools/logqlcheck` (separate module: Loki 3.6 pins an older Prometheus
  than configcheck): Loki rules and dashboard LogQL parse with Loki's
  parser, selectors only use OTLP index labels, alert conventions,
  runbook anchors, panic alert matches the logged message, dashboards only
  graph recorded log series. CI also runs `loki -verify-config`.
- Overview dashboard: *Logs and alerts* row with log rate by severity
  (severity colours) and an alert list across both rulers.
- Chart: `lokiRules` ConfigMap for the Loki chart's rules sidecar.
- Runbooks for both alerts; README section + screenshots
  (`logs-and-alerts.png`, refreshed `trace.png`).
- Smoke test: Loki rules loaded/healthy, remote-written series in
  Prometheus, both LogQL alerts reach Alertmanager (~2.5 min total now).

Test status: 48 Go tests (55 with subtests) pass with `-race`; 6
configcheck tests; 3 logqlcheck tests; 12 promtool groups; smoke 28 checks
pass on a fresh compose stack; golangci-lint 0 issues (both modules);
helm lint --strict clean; `loki -verify-config` passes.

## Run 4 - Dec 8, 10:40 AM

Done:
- `Kubernetes` CI workflow (`.github/workflows/kind.yml`): kind cluster,
  `scripts/kind-up.sh` installs kube-prometheus-stack 82.16.0, Tempo chart
  1.24.4 (Tempo 2.9.0) and Loki chart 6.55.0 (Loki 3.6.0) from their OCI
  registries with values in `deploy/kind/`, builds + side-loads the four
  images and installs otel-shop; `scripts/kind-smoke.sh` port-forwards
  everything to the compose ports, checks the operator loaded every
  PrometheusRule group, ServiceMonitor targets are up and the Grafana
  sidecar imported the dashboards into *OTel Stack*, then runs
  `scripts/smoke.sh` (28 checks) against the cluster. ~8 min. Green on
  7fa0f40.
- Two real bugs the job found and fixed: (1) service pods were stuck in
  CreateContainerConfigError: runAsNonRoot cannot be verified for
  distroless's named `nonroot` user -> image `USER 65532:65532` and chart
  `runAsUser/runAsGroup: 65532`; (2) the Loki rules sidecar only watched
  its own namespace -> `sidecar.rules.searchNamespace: ALL`.
- `tools/configcheck/kind_test.go`: 5 tests pinning the joins between the
  kind values and the chart (datasource UIDs = compose's, sidecar labels /
  namespaces / folder annotation, ruler local dir + `fake` tenant = chart
  annotation, ruler Alertmanager + remote-write URLs, collector endpoints,
  numeric non-root UID).
- README: Kubernetes badge, "Whole stack on kind" section, test table row.

Test status: 48 Go tests (55 with subtests) pass with `-race`; 11
configcheck tests; 3 logqlcheck tests; golangci-lint 0 issues (all
modules); helm lint --strict clean; kind job 31 checks pass in CI
(3 Kubernetes-specific + 28 smoke).

Local notes: kind cannot run in this sandbox (runc inside the kind node
fails), and the Helm chart repos / ghcr chart blobs are blocked by the
proxy, so the kind job was developed against CI. Chart versions were found
via the ghcr.io tags API (`/v2/<repo>/tags/list`), which is reachable.

## Run 5 - Dec 8, 4:40 PM

Done:
- Scale-out collector topology. `deploy/otel-collector/gateway.yaml`:
  gateways export SDK metrics and logs directly and send traces through
  the `loadbalancing` exporter (`routing_key: traceID`, DNS resolver on
  `SAMPLER_HOSTNAME`). Samplers run `config.yaml` merged with
  `deploy/otel-collector/sampler.yaml` (traces on `otlp/loadbalanced`,
  so `receiver="otlp"` counts the edge once). Every collector tags its
  metrics with `collector.instance` (host name) because several targets
  now export the same series under honoured job/instance labels.
- `docker-compose.scale-out.yml` (2 gateways as `otel-collector`, 2
  samplers); Prometheus discovers all collectors through DNS
  (`otel-collector-metrics` alias, `dns_sd_configs`).
- Chart `collector.scaleOut.{enabled,gateways,samplers}`: gateway tier
  keeps the `<release>-collector` Service, samplers behind a headless
  `<release>-collector-sampler` Service; shared `otel-shop.collector`
  template; ServiceMonitor selects both tiers. kind values enable it
  (2+2); `kind-smoke.sh` expects 2 targets per collector pod and runs
  `scripts/scale-out-check.sh`.
- `scripts/scale-out-check.sh`: every gateway resolved every sampler,
  every sampler gets spans and exports span metrics, no failed backend
  sends, and fewer than 50% of service-graph edges expire unpaired.
  Measured: single collector ~9%, traceID routing ~13%, deliberately
  broken `routing_key: service` 91-93% (the check fails, verified).
- Alerts `OTelCollectorTraceAffinityBroken` (ticket, unpaired edge ratio
  > 50% for 15m) and `OTelCollectorLoadBalancerNoBackends` (page) with
  promtool tests and runbooks; pipeline dashboard *Scale-out* row;
  "accepted" panels count `receiver="otlp"` only.
- Smoke test: Grafana datasource health (Prometheus/Loki health API,
  Tempo through the datasource proxy, Alertmanager through Grafana's
  alerting API `/api/alertmanager/<uid>/api/v2/status`; the datasource
  status must be `ready`, or `disabled` for the single-replica Alertmanager
  prometheus-operator runs without a peer mesh, which is what failed the
  first kind run). 32 checks.
  `retry` now prints the last answer on timeout.
- CI: compose smoke is a matrix (single, scale-out + scale-out checks);
  `otelcol validate` for gateway and merged sampler configs; kubeconform
  on the scale-out render.
- configcheck `scaleout_test.go`: 5 tests (merge semantics, merged
  sampler wiring, gateway routing/port, compose DNS discovery, kind runs
  scale-out).

Test status: 48 Go tests (55 with subtests) pass with `-race`; 16
configcheck tests; 3 logqlcheck tests; 15 promtool groups; smoke 32
checks pass locally on both compose topologies, scale-out check passes;
golangci-lint 2.15 0 issues (all modules); helm lint --strict clean
(default and scale-out); `otelcol validate` passes for all three configs.
The kind job (scale-out on Kubernetes) can only run in CI.

## Run 6 - Dec 8, 10:40 PM (final polish)

Done:
- Real bug found while refreshing screenshots: the overview dashboard's
  Service variable and the `ShopServiceTelemetryMissing` page alert both
  selected `target_info{service_namespace="shop"}` / by `service_name`.
  The collector's Prometheus exporter does not put resource attributes on
  target_info (it maps service.namespace/name to `job`), so the variable
  was empty (every RED panel showed "No data" on a fresh load) and the
  alert could never fire. The promtool test passed only because it used
  hand-written series. Fixed: the variable lists services from
  `http_server_request_duration_seconds_count`, the alert uses
  `go_memory_used_bytes` (every service, loadgen included, exports it with
  resource labels); the promtool test now also carries a realistic
  target_info series.
- Guards so it stays fixed: configcheck rejects any rule or dashboard
  selector that filters target_info on a `service_*` label (verified it
  fails on the old files); smoke test runs the variable's selector
  through Grafana's datasource proxy and checks every service is visible
  to the telemetry-missing alert (33 checks).
- README drift tests (`tools/configcheck/readme_test.go`): every alert in
  the Prometheus and Loki rule files has a row in the README alert table,
  every env var the Go code or collector configs read is documented. They
  found 2 missing alerts and 12 missing variables, now documented
  (service resource attributes, SHUTDOWN_TIMEOUT, RESTOCK_INTERVAL,
  loadgen flags/env, collector TEMPO/LOKI endpoints, SAMPLER_HOSTNAME).
- Screenshots: overview refreshed (service map, storefront selected), new
  `docs/images/scale-out.png` of the pipeline dashboard's Scale-out row
  taken on the 2+2 compose stack.
- `scripts/build-local-images.sh` uses the numeric `USER 65532:65532` like
  the real Dockerfile.

Test status: 48 Go tests (55 with subtests) pass with `-race`; 18
configcheck tests; 3 logqlcheck tests; 15 promtool groups (22 rules
checked); smoke 33 checks and the scale-out check pass on the local
scale-out compose stack; golangci-lint 0 issues (all modules); helm lint
--strict clean (default and scale-out); `otelcol validate` passes.

## Slot finished

This was the last run of the Dec 7-8 slot. Ideas if the project is
revisited: label the Scale-out panels by `collector_instance` instead of
scrape IP; add a Grafana panel for the `user`/`unknown` virtual nodes the
service graph shows for root spans and unpaired client spans; exemplar
click-through check in the smoke test.

## Improvement - Dec 9, 3:20 AM (exemplars that always open a trace)

Found: with tail sampling, exemplars recorded before the sampling decision
(SDK `trace_based` filter, and the pre-sampling `spanmetrics` connector)
mostly named traces Tempo dropped. Measured on the compose stack: 19 of 72
exemplar trace IDs (26%) resolved in Tempo.

Done:
- `spanmetrics/exemplars` connector on the `traces/sampled` pipeline (next
  to the Tempo exporter), namespace `traces.kept`, unit seconds, max 5
  exemplars per data point; the only exemplar source. Exemplars off on the
  pre-sampling `spanmetrics`; services set
  `OTEL_METRICS_EXEMPLAR_FILTER=always_off` (compose and chart).
  Sampler config's metrics receivers include the new connector.
- Overview latency panel: exemplars from a hidden 4th query on
  `traces_kept_duration_seconds_bucket` (series hidden from graph, legend,
  tooltip; checked in a Grafana render).
- Smoke test: exemplars from kept traces exist; every shop exemplar's trace
  ID resolves in Tempo (35 checks). Verified it fails when one service
  records SDK exemplars again.
- `tools/configcheck/exemplars_test.go`: 4 tests (wiring in single and
  merged sampler configs, SDK exemplars off in both deployments, dashboard
  exemplar queries read kept traces and hide the series, no rule reads
  `traces_kept_*`), each verified to fail on the old setup.

Result: 44/44 exemplar trace IDs resolve (single collector), 63/63
(scale-out). Test status: 48 Go tests, 22 configcheck, 3 logqlcheck, smoke
35 checks on both compose topologies, scale-out check passes, lint clean,
helm lint --strict clean, `otelcol validate` passes for both configs.

## Improvement - Dec 14, 1:20 PM (durable delivery through backend outages)

Found: the Tempo and Loki exporters used the collector defaults, an
in-memory queue and a 5-minute retry budget. A backend outage longer than
5 minutes dropped data, and a collector restart during any outage dropped
the whole backlog. Verified: with the old config, checkouts placed while
Tempo and Loki were down never reached Tempo after a collector restart.

Done:
- `file_storage/queue` extension (`/var/lib/otelcol/queue`) and on-disk
  `sending_queue` (5000 batches) on `otlp/tempo` and `otlphttp/loki` in
  config.yaml (single collector and samplers) and on the gateways'
  `otlphttp/loki`; `retry_on_failure.max_elapsed_time: 0s`, so the queue
  size, not a timer, bounds the backlog.
- Compose: named volume for the single collector, an anonymous volume per
  replica in the scale-out file (replicas must not share a directory);
  collectors run as root in compose only, like tempo/loki, to write the
  root-owned volume. Chart: size-capped emptyDir
  (`collector.queueStorage.sizeLimit`, 1Gi).
- Alerts `OTelCollectorExportStalled` (ticket: backlog and nothing sent for
  5m) and `OTelCollectorExportQueueNearlyFull` (page: > 80% for 2m) with
  promtool tests and runbooks; `OTelCollectorExportFailures` now means a
  permanent error. Pipeline dashboard: *Export queue fill* (% of capacity)
  and *sent / dropped by a full queue* replace the raw queue-size panel.
- `scripts/outage-check.sh`: stops Tempo and Loki, places 8 force-sampled
  checkouts, waits for both backlogs, restarts every collector, starts the
  backends, requires all 8 traces (3 services) in Tempo and their logs in
  Loki, and the backlog to drain. CI runs it after the smoke test for both
  topologies.
- `tools/configcheck/durability_test.go`: 4 tests (every backend exporter
  in config, gateway and merged sampler queues on an enabled file_storage
  extension at the mounted path with unlimited retries; the check rejects
  the old config; compose mounts a volume, one per replica; the rendered
  chart mounts a size-capped emptyDir). Verified they fail on the old files.

Test status: 48 Go tests pass with `-race`; 26 configcheck; 3 logqlcheck;
17 promtool groups; smoke 35 checks, outage check and scale-out check pass
locally (outage check on both topologies); golangci-lint 0 issues; helm
lint --strict clean (default and scale-out); `otelcol validate` passes for
all three configs.

Next ideas: StatefulSet + PVC for the samplers so the queue survives pod
deletion; label the Scale-out panels by `collector_instance`.

## Improvement - Dec 20, 1:20 PM (export queues that survive the pod)

Why: the chart kept the on-disk export queues in an emptyDir, which
survives a container restart but not the pod, so a rollout, eviction or
node drain during a Tempo/Loki outage dropped the backlog (the gap noted
at the end of the previous run).

Done:
- `collector.queueStorage.persistence` (enabled, size, storageClassName,
  retainOnUninstall). On: every collector tier renders as a StatefulSet
  (serviceName = its Service, `podManagementPolicy: Parallel`,
  `persistentVolumeClaimRetentionPolicy.whenScaled: Retain`, whenDeleted
  Delete unless retainOnUninstall) with a `queue` volumeClaimTemplate
  (ReadWriteOnce) at /var/lib/otelcol and `fsGroup: 65532` +
  `fsGroupChangePolicy: OnRootMismatch`. Off (default): unchanged
  Deployment + emptyDir.
- `scripts/outage-check.sh` takes `PLATFORM=k8s`: scales the tempo and
  loki StatefulSets to 0, deletes every collector pod, waits for the
  rollouts, checks every pod UID changed, scales the backends back. The
  compose path is the same as before. `kind-smoke.sh` runs it when the
  release has persistence on; `deploy/kind/otel-shop.yaml` turns it on.
- `tools/configcheck/persistence_test.go`: 3 tests rendering the chart with
  `helm template` (single, scale-out with a storage class, kind values;
  the check rejects the default emptyDir render; retainOnUninstall maps to
  whenDeleted). Fails rather than skips without helm when `CI` is set.
- CI kubeconform also validates the kind-values render (StatefulSets).
- README: "Surviving the pod, not just the container" under Durable
  delivery; Kubernetes and Testing sections updated.

Test status: 48 Go tests pass with `-race`; 29 configcheck (3 new);
helm lint --strict clean with persistence on; kubeconform valid for the
persistent render; the kind outage run is verified in CI only (kind cannot
run pods in this sandbox).

Next ideas: queue-size-based HPA or KEDA for the samplers; an alert on
orphaned queue claims after a scale-down.

## Improvement - Dec 27, 1:20 PM (dead man's switch for the alerting pipeline)

Why: every alert depended on Prometheus evaluating it and Alertmanager
delivering it, and nothing noticed if either died.

Done:
- `Watchdog` rule (`vector(time())`, severity none) whose `evaluated_at`
  annotation carries the evaluation time; Alertmanager relays it every 30s
  to the new `deadman` service (compose config and the kind values).
- `cmd/deadman`, `internal/deadman`: `POST /heartbeat`, `GET /status`,
  notifies `DEADMAN_NOTIFY_URL` directly (retry, hourly repeat, resolve).
  It goes by the evaluation time, because Alertmanager relays the last
  Watchdog for ~4 minutes after Prometheus dies.
- Chart: `services.deadman` (1 replica) and `services.<name>.envFromSecret`.
- `scripts/deadman-check.sh` (compose, single topology in CI): stops
  Prometheus, then Alertmanager. Measured: noticed after 112s and 180s.
- Smoke test check 36 (heartbeats arrive), also on kind; 3 configcheck
  tests for the rule/route/service contract; a promtool group; runbook.

Test status: 59 Go tests pass with `-race`; 32 configcheck; 3 logqlcheck;
18 promtool groups; smoke 36 checks and the deadman check pass locally.
The kind route is verified in CI only.

Next ideas: queue-size-based HPA or KEDA for the samplers (a backend outage
also fills the queue, so scale on CPU or throughput instead); an alert on
orphaned queue claims after a scale-down.

## Improvement - Jan 1, 7:10 PM IST (autoscaled samplers that drain)

Why: the sampler tier had a fixed size, and removing a sampler lost traces:
gateways keep sending to it until DNS catches up, and the `loadbalancing`
exporter does not re-route a batch whose sampler is gone.

Done:
- `collector.scaleOut.drainSeconds` (45): `preStop` sleep on the samplers
  plus a longer grace period; also covers rollouts and node drains. Left
  out below Kubernetes 1.30.
- `collector.scaleOut.autoscaling`: HPA (CPU) on the sampler StatefulSet.
  The chart refuses it without scale-out, persistent queues or a CPU
  request, and stops setting `replicas` when it is on.
- Alert `OTelCollectorBacklogStranded` + promtool group + runbook.
- `scripts/autoscale-check.sh`, run by `kind-smoke.sh`: 2 -> 3 -> 2
  samplers under load. First CI run: 194 traces placed during the
  scale-down, all whole. A control run with `drainSeconds: 0` lost 7 of
  81 and failed the check. `kind-up.sh` installs metrics-server 0.9.2.
- `tools/configcheck/autoscaling_test.go`: 4 tests.
- Bug found by a red CI run: with Alertmanager down, `deadman` could blame
  Prometheus. It took any heartbeat younger than the timeout as proof that
  Alertmanager still delivers, but the last one always arrives later than
  its evaluation. It now has to be younger than half the timeout.
- Second red CI run: Loki 3.6.0 panicked on startup in its pattern-ingester
  tee and stayed down. Turned `pattern_ingester` off (reason in
  `deploy/loki/loki.yaml`). 15 local starts did not reproduce the panic.

Local note: a `go install`ed helm renders for an old default Kubernetes
version; pass `--kube-version 1.33.0` to see the preStop hook.

Test status: 60 Go tests pass with `-race`; 36 configcheck; 3 logqlcheck;
19 promtool groups.

Next ideas: scale the gateways (stateless, CPU); `resolver.k8s` instead of
DNS, which would shorten the drain.
