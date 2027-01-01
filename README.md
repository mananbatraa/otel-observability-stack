# otel-observability-stack

[![CI](https://github.com/mananbatraa/otel-observability-stack/actions/workflows/ci.yml/badge.svg)](https://github.com/mananbatraa/otel-observability-stack/actions/workflows/ci.yml)
[![Kubernetes](https://github.com/mananbatraa/otel-observability-stack/actions/workflows/kind.yml/badge.svg)](https://github.com/mananbatraa/otel-observability-stack/actions/workflows/kind.yml)

A small shop built from three Go microservices, instrumented end to end
with **OpenTelemetry** (traces, metrics, logs, context and baggage
propagation), shipped through an **OTel Collector** into **Tempo**,
**Loki** and **Prometheus**, and explored in **Grafana** with provisioned
dashboards. Alerting is built on **SLOs with multi-window, multi-burn-rate
alerts** plus **LogQL alerts from the Loki ruler**, every alert has a
runbook, and every piece of configuration is tested in CI. It runs with one `docker compose up`, or on Kubernetes from
the Helm chart.

![Service overview dashboard](docs/images/shop-overview.png)

## What it shows

- **One trace per request across services.** W3C `traceparent` crosses
  every HTTP hop; a checkout is one trace from the load generator through
  storefront, orders and catalog, including internal spans for the order
  workflow and the payment call.
- **Baggage.** The storefront puts `customer.tier` in W3C baggage; orders
  reads it and labels spans and business metrics with it.
- **Logs joined to traces.** `slog` writes JSON to stdout *and* ships the
  same record over OTLP with trace and span IDs. Loki stores `trace_id` as
  structured metadata, and Grafana links each log line to its trace.
- **Exemplars that always open a trace.** Latency graphs carry trace IDs;
  click a dot to open that trace. The exemplars are recorded *after* tail
  sampling, so every one names a trace Tempo stored (before this, 3 in 4
  led to "trace not found"; see [Exemplars and tail sampling](#exemplars-and-tail-sampling)).
- **Traces turned into metrics.** The collector's `spanmetrics` and
  `servicegraph` connectors produce RED metrics and service-graph edges.
- **Tail sampling that keeps the right traces.** Metrics are computed from
  100% of spans; Tempo then stores every error, every trace slower than the
  latency SLO, every request sent with `baggage: debug.force_sample=true`,
  and a 10% baseline of the rest.
- **No telemetry lost to a backend outage.** The Tempo and Loki exporters
  queue on disk and retry until the backend is back, so traces and logs
  sent while Tempo and Loki are down arrive once they return, even if the
  collector restarts in between. CI proves it on every push (see
  [Durable delivery](#durable-delivery)).
- **SLOs, not thresholds.** Two SLOs (availability, checkout latency) with
  page and ticket alerts following the Google SRE workbook, Alertmanager
  routing and inhibition, and runbooks.
- **Alerts from logs too.** The Loki ruler evaluates LogQL rules: an
  error-log burst tickets, a recovered handler panic pages, both through
  the same Alertmanager. A LogQL recording rule turns log volume by
  severity into a Prometheus series via remote write.
- **An alert for when alerting is down.** An always-firing Watchdog alert
  flows through Prometheus and Alertmanager into a small dead man's
  switch, which notifies on its own when the heartbeat stops. CI kills
  each half of the pipeline and requires it to be noticed (see
  [Dead man's switch](#dead-mans-switch)).
- **Failure on demand.** `PUT /admin/faults` injects errors, latency or
  panics into any service so you can watch the burn-rate and log alerts fire.
- **Everything is tested.** Go tests assert on the spans, metrics and logs
  the services emit; promtool unit-tests the alerts; a Go test parses
  every PromQL query in rules and dashboards and Loki's own parser checks
  every LogQL query; CI boots the whole stack, follows one checkout through
  Tempo, Loki and Prometheus, and makes both log alerts fire.

## Architecture

```mermaid
flowchart LR
  subgraph shop["Go services (OTel SDK)"]
    LG[loadgen] -->|HTTP + traceparent + baggage| SF[storefront :8080]
    SF --> OR[orders :8081]
    SF --> CA[catalog :8082]
    OR -->|reserve / release stock| CA
    OR -.->|payment.charge span| PAY[(simulated gateway)]
  end

  LG & SF & OR & CA -->|OTLP/gRPC: traces, metrics, logs| COL

  subgraph COL["OTel Collector"]
    direction TB
    R[otlp receiver] --> P[memory_limiter -> batch]
    P --> SM[spanmetrics + servicegraph connectors]
    P -->|forward connector| TS[tail_sampling: errors, slow, forced, 10%]
  end

  TS -->|OTLP traces| TEMPO[Tempo]
  COL -->|OTLP logs| LOKI[Loki]
  COL -->|":8889 metrics + exemplars"| PROM[Prometheus]
  PROM -->|SLO + symptom alerts| AM[Alertmanager]
  LOKI -->|"ruler: LogQL alerts"| AM
  AM -->|Watchdog heartbeat| DM[deadman]
  DM -.->|when heartbeats stop| HOOK[your webhook]
  LOKI -.->|"ruler: recording rules (remote write)"| PROM
  TEMPO & LOKI & PROM & AM --> G[Grafana]
```

| Service | Does | Telemetry of note |
| --- | --- | --- |
| `storefront` | Public API: `GET /api/products`, `POST /api/checkout`, `GET /api/orders/{id}` | sets `customer.tier` baggage, `shop.checkout.duration` |
| `orders` | Reserve stock, charge payment, release stock if payment is declined | `orders.place` and `payment.charge` spans, `shop.orders{outcome}`, `shop.order.value`, structured logs |
| `catalog` | Products and all-or-nothing stock reservations | `catalog.reserve` span, `shop.catalog.stock` gauge, `shop.catalog.reservations{result}` |
| `loadgen` | Open-loop traffic at a fixed arrival rate (browse/checkout mix) | starts every trace, so traces show the client view |
| `deadman` | Dead man's switch for Prometheus and Alertmanager: `POST /heartbeat`, `GET /status` | logs `alerting pipeline is silent`; notifies `DEADMAN_NOTIFY_URL` directly |

Shared code lives in `internal/`: `telemetry` (providers, resource,
propagators, log fan-out, histogram views), `httpserver` (route-named
spans, route-labelled metrics, probes excluded from telemetry, panic
recovery, graceful shutdown with a readiness drain), `faults`, `config`.

## Run it

```bash
docker compose up -d --build
./scripts/smoke.sh                     # end-to-end check, ~2 min (waits for the log alerts)
```

| URL | What |
| --- | --- |
| http://localhost:3000 | Grafana (anonymous admin), folder *OTel Stack* |
| http://localhost:8080/api/products | Storefront |
| http://localhost:9090/alerts | Prometheus alerts |
| http://localhost:9093 | Alertmanager |
| http://localhost:8083/status | Dead man's switch: is alerting itself working? |

Make it break and watch the SLO burn:

```bash
curl -X PUT localhost:8082/admin/faults -d '{"error_rate":0.1}'   # 10% catalog errors
curl -X PUT localhost:8081/admin/faults -d '{"latency_ms":250}'   # slow orders
# ...a few minutes later SLOBurnRateCritical fires; clear with:
curl -X PUT localhost:8082/admin/faults -d '{"error_rate":0}'
curl -X PUT localhost:8081/admin/faults -d '{"latency_ms":0}'
curl -X PUT localhost:8082/admin/faults -d '{"panic_rate":1}'   # catalog panics -> ShopHandlerPanic pages
```

The `PUT` body replaces the settings, so omitted fields go back to zero.

![SLO dashboard while faults are injected](docs/images/slo.png)

A failing checkout as one trace across storefront, orders and catalog
(error responses include the `trace_id`, so a user report points straight
at it):

![Trace in Tempo](docs/images/trace.png)

Run the services without Docker (telemetry disabled):

```bash
TELEMETRY_EXPORTER=none go run ./cmd/catalog &
TELEMETRY_EXPORTER=none go run ./cmd/orders &
TELEMETRY_EXPORTER=none go run ./cmd/storefront &
go run ./cmd/loadgen -rps 20 -duration 30s     # prints a latency summary
```

### Kubernetes

```bash
helm install shop charts/otel-shop -n shop --create-namespace \
  --set collector.tempoEndpoint=tempo.observability:4317 \
  --set collector.lokiEndpoint=http://loki.observability:3100/otlp
# or, without Helm:
kubectl create namespace shop && kubectl -n shop apply -f deploy/k8s/otel-shop.yaml
```

The chart deploys the services (readiness/liveness probes, PDBs,
restricted security context, `k8s.pod.name` etc. from the downward API),
an OTel Collector (on-disk export queues in a size-capped emptyDir,
`collector.queueStorage.sizeLimit`, or on a PersistentVolumeClaim per pod
with `collector.queueStorage.persistence.enabled`, see
[Durable delivery](#durable-delivery)), a `ServiceMonitor`, the SLO and alert rules as
`PrometheusRule`s, and the dashboards as ConfigMaps for the Grafana
sidecar. It expects the prometheus-operator CRDs (kube-prometheus-stack)
and Tempo/Loki from their upstream charts; disable the CRD objects with
`--set collector.serviceMonitor.enabled=false,prometheusRule.enabled=false`.

#### Whole stack on kind

```bash
./scripts/kind-up.sh      # kind cluster + kube-prometheus-stack, Tempo, Loki, otel-shop (~5 min)
./scripts/kind-smoke.sh   # port-forwards, then the same smoke test as compose
```

`kind-up.sh` installs the upstream charts at pinned versions from their
OCI registries with the values in `deploy/kind/`, builds the four images
and side-loads them into the cluster. Every join between the charts is
configuration, so each one is checked twice: statically by
`tools/configcheck` (datasource UIDs match what the dashboards use, the
Grafana and Loki sidecars watch every namespace and select the chart's
ConfigMap labels, the Loki rules land in the ruler's `fake` tenant
directory, the ruler's Alertmanager and remote-write URLs, the collector's
Tempo/Loki endpoints), and live by the `Kubernetes` CI workflow, which
runs both scripts on every push. On top of the compose smoke test it
checks that the operator's Prometheus loaded every `PrometheusRule` group,
that the `ServiceMonitor` targets of every collector pod are up, and that the Grafana
sidecar put the dashboards in the *OTel Stack* folder. The kind values run
the [scale-out collector topology](#scaling-out-the-collector) (2 gateways,
2 samplers), so the job also proves trace-ID routing over a headless
Service with `scripts/scale-out-check.sh`. They also put the export
queues on PersistentVolumeClaims, and `scripts/outage-check.sh` (with
`PLATFORM=k8s`) scales Tempo and Loki to zero, **deletes every collector
pod** and requires every checkout placed during the outage to arrive. The
whole job takes about 10 minutes.

The job paid for itself on its first two runs: the service pods could not
start under `runAsNonRoot` because distroless's `nonroot` user is a name
the kubelet cannot verify (fixed with a numeric UID in the image and the
chart), and Loki's rules sidecar only watched its own namespace, so the
LogQL alerts never loaded. Neither shows up in `helm lint`, `kubeconform`
or compose.

## Configuration

All services read the same environment variables:

| Variable | Default | Meaning |
| --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `localhost:4317` | Collector address (standard OTel variable) |
| `OTEL_SERVICE_NAME` | per service | `service.name` resource attribute |
| `OTEL_RESOURCE_ATTRIBUTES` | | Extra resource attributes, merged last |
| `SERVICE_VERSION` | `dev` | `service.version` resource attribute |
| `DEPLOYMENT_ENVIRONMENT` | `local` | `deployment.environment.name` resource attribute |
| `TELEMETRY_EXPORTER` | `otlp` | `otlp` or `none` |
| `TRACE_SAMPLE_RATIO` | `1` | Parent-based ratio for root spans |
| `METRIC_EXPORT_INTERVAL` | `10s` | Metric push interval |
| `OTEL_METRICS_EXEMPLAR_FILTER` | `trace_based` (compose, chart: `always_off`) | Standard OTel variable; off because the collector records exemplars after tail sampling |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ADDR` | per service | Listen address |
| `FAULT_ERROR_RATE`, `FAULT_LATENCY` | `0` | Initial fault injection |
| `SHUTDOWN_DRAIN_DELAY` | `0s` | Keep serving after readiness flips (chart: 5s) |
| `SHUTDOWN_TIMEOUT` | `10s` | Deadline for in-flight requests and telemetry flush on shutdown |
| `CATALOG_URL`, `ORDERS_URL` | localhost | Downstream services |
| `PAYMENT_DECLINE_RATE` | `0.03` | orders: simulated gateway decline rate |
| `RESTOCK_INTERVAL` | `30s` | catalog: how often stock is topped back up to its initial level |
| `DEADMAN_TIMEOUT` | `3m` | deadman: how old the newest Watchdog evaluation may get |
| `DEADMAN_NOTIFY_URL` | | deadman: webhook to POST to (Slack-compatible JSON); empty only logs. Helm: put it in a Secret named by `services.deadman.envFromSecret` |
| `DEADMAN_REPEAT_INTERVAL` | `1h` | deadman: how often a lasting silence is notified again |

The load generator takes flags, each with an environment fallback:

| Variable | Flag | Default | Meaning |
| --- | --- | --- | --- |
| `TARGET_URL` | `-target` | `http://localhost:8080` | Storefront base URL |
| `RPS` | `-rps` | `10` | Arrival rate per second (open loop) |
| `DURATION` | `-duration` | `0` | Run time, `0` runs until interrupted |
| `CHECKOUT_RATIO` | `-checkout-ratio` | `0.3` | Share of requests that check out |

The collector configs read:

| Variable | Default | Meaning |
| --- | --- | --- |
| `TAIL_SAMPLING_PERCENT` | `10` | Share of ordinary traces Tempo keeps (Helm: `collector.tailSamplingPercent`) |
| `TEMPO_OTLP_ENDPOINT` | | Tempo OTLP/gRPC address (Helm: `collector.tempoEndpoint`) |
| `LOKI_OTLP_ENDPOINT` | | Loki OTLP/HTTP base URL (Helm: `collector.lokiEndpoint`) |
| `SAMPLER_HOSTNAME` | | Gateways only: DNS name that resolves to every sampler (a headless Service on Kubernetes) |

## Tail sampling

The collector splits the trace path in two so sampling never skews the
numbers the SLOs are built on:

1. The `traces` pipeline sends **every** span to the `spanmetrics` and
   `servicegraph` connectors, and to a `forward` connector.
2. The `traces/sampled` pipeline runs `tail_sampling`, which waits 10s for
   a trace's spans and keeps it if any policy matches:

| Policy | Keeps | Why |
| --- | --- | --- |
| `errors` | any span with status ERROR | every failure is debuggable |
| `slow` | traces over 300 ms | matches the checkout latency SLO, so slow exemplars resolve |
| `force-sample` | spans with `debug.force_sample=true` | on-demand tracing: send `baggage: debug.force_sample=true` and every service copies it onto its server span |
| `baseline` | `TAIL_SAMPLING_PERCENT` of the rest | what normal looks like |

With the default load (20 req/s, about 3% payment declines) Tempo stores
about 9% of spans. During a fault-injection burst the share rises because
every failed trace is kept:

![Tail sampling row of the Telemetry pipeline dashboard](docs/images/tail-sampling.png)

`OTelCollectorTailSamplingDroppedEarly` tickets when the sampler evicts
traces before deciding (`num_traces` too small for the traffic).

### Exemplars and tail sampling

An exemplar is a trace ID attached to a histogram bucket, and Grafana draws
it as a dot that opens the trace. Recorded the usual way, by the SDK when
the request ends, it is chosen before the collector decides which traces to
keep, so most dots pointed at traces Tempo never stored. Measured on the
compose stack at the default load: **19 of 72 exemplar trace IDs (26%)
resolved in Tempo**.

Now exemplars come from one place, after the sampling decision:

- `spanmetrics/exemplars`, a second spanmetrics connector, is fed by the
  `traces/sampled` pipeline next to the Tempo exporter, so every exemplar
  it emits names a trace that was exported. Its series use their own
  namespace (`traces_kept_duration_seconds_*`) and seconds, the unit of the
  latency panels.
- The services set `OTEL_METRICS_EXEMPLAR_FILTER=always_off`, and the
  pre-sampling `spanmetrics` connector has exemplars disabled.
- The overview's latency panel takes its exemplars from a fourth query on
  the kept-trace histogram, hidden from the graph, legend and tooltip:
  kept traces are mostly errors and slow requests, so their percentiles
  are biased and only the dots are shown.

After the change: **44 of 44 (100%) resolved**, and every exemplar in
Prometheus comes from the kept-trace histogram. The smoke test asserts it
on every run (every shop exemplar's trace ID is fetched from Tempo; it
fails within seconds if a service records exemplars again), and
`tools/configcheck/exemplars_test.go` pins the wiring: only the
post-sampling connector emits exemplars (single and scale-out sampler
configs), both deployments switch SDK exemplars off, every dashboard
exemplar query reads the kept-trace histogram and hides its series, and
no recording or alert rule reads the biased `traces_kept_*` series.

### Scaling out the collector

Tail sampling and `servicegraph` both need every span of a trace in one
process, so a single collector cannot simply get more replicas (the chart
refuses `collector.replicas > 1`). The scale-out topology splits it into
two tiers:

```mermaid
flowchart LR
  S[services] -->|OTLP| G1[gateway 1] & G2[gateway 2]
  G1 & G2 -->|"loadbalancing exporter<br/>hash(trace ID) -> sampler"| S1[sampler 1] & S2[sampler 2]
  G1 & G2 -->|SDK metrics :8889| PROM[Prometheus]
  G1 & G2 -->|logs| LOKI[Loki]
  S1 & S2 -->|"spanmetrics, servicegraph :8889"| PROM
  S1 & S2 -->|tail-sampled traces| TEMPO[Tempo]
```

- **Gateways** (`deploy/otel-collector/gateway.yaml`) take all OTLP
  traffic, export metrics and logs directly, and send traces through the
  `loadbalancing` exporter with `routing_key: traceID`. Its DNS resolver
  re-reads the sampler set every 5 s (a headless Service on Kubernetes, a
  compose service with replicas locally) and places the samplers on a
  consistent-hash ring, so a sampler joining or leaving moves only its
  share of trace IDs.
- **Samplers** run `config.yaml` merged with `deploy/otel-collector/sampler.yaml`
  (`--config=config.yaml --config=sampler.yaml`), so the sampling policies
  and connectors are defined once for both topologies. Spans arrive on an
  `otlp/loadbalanced` receiver, which keeps `receiver="otlp"` meaning
  "taken in at the edge" on the pipeline dashboard.
- Several collectors now expose the same series (every sampler has
  spanmetrics for every service), and Prometheus honours the exported
  `job`/`instance` labels, so each collector adds `collector.instance`
  (its host name) to its metrics; aggregated queries are unaffected.

```bash
docker compose -f docker-compose.yml -f docker-compose.scale-out.yml up -d --build
./scripts/smoke.sh && ./scripts/scale-out-check.sh
helm install otel-shop charts/otel-shop --set collector.scaleOut.enabled=true   # gateways: 2, samplers: 2
```

How do we know traces really stay whole? `servicegraph` pairs each client
span with its server span; an edge whose other half went to a different
sampler expires unpaired. Measured on the compose stack under load:

| Topology | Unpaired service-graph edges |
| --- | --- |
| single collector | ~9% (root spans from the load generator, batches straddling the 5 s TTL) |
| 2 gateways -> 2 samplers, `routing_key: traceID` | ~13% |
| 2 gateways -> 2 samplers, `routing_key: service` (deliberately broken) | 91-93% |

The pipeline dashboard's *Scale-out* row shows the same thing live: spans
split evenly across the samplers, every gateway resolving both samplers,
and the unpaired-edge ratio sitting near 13%:

![Scale-out row of the Telemetry pipeline dashboard](docs/images/scale-out.png)

`scripts/scale-out-check.sh` asserts that ratio stays under 50%, that every
gateway resolved every sampler, that every sampler receives spans and
exports span metrics, and that no gateway fails to deliver. CI runs it on
the compose scale-out stack and on kind (where the chart runs 2 gateways
and 2 samplers). `OTelCollectorTraceAffinityBroken` alerts on the same
ratio in production and `OTelCollectorLoadBalancerNoBackends` pages when a
gateway resolves no sampler.

#### Adding and removing samplers

```bash
helm upgrade --install shop charts/otel-shop -n shop \
  --set collector.scaleOut.enabled=true \
  --set collector.queueStorage.persistence.enabled=true \
  --set collector.scaleOut.autoscaling.enabled=true     # 2-6 samplers at 70% CPU; needs metrics-server
```

Adding a sampler is easy; removing one is where traces get lost. The pod
leaves the headless Service at once, but a gateway keeps sending to it
until it sees the new DNS answer, and the `loadbalancing` exporter does not
re-route a batch whose sampler is gone
([contrib#1690](https://github.com/open-telemetry/opentelemetry-collector-contrib/issues/1690)).
So a terminating sampler first keeps running for
`collector.scaleOut.drainSeconds` (45 s: a 30 s CoreDNS TTL, the 5 s
resolver interval and the 10 s `decision_wait`), with a `preStop` sleep
because the collector image has no shell. This covers rollouts and node
drains too, and needs Kubernetes 1.30+.

The `HorizontalPodAutoscaler` is built around the same risk:

- **It scales on CPU, not on queue size.** The export queue grows when
  Tempo is down, and more samplers cannot fix that.
- **It gives samplers up slowly**: one at a time, after 10 quiet minutes.
  Every change of the ring splits the traces in flight.
- **It requires persistent queues.** A scale-down during an outage leaves
  the backlog on the removed pod's claim instead of deleting it. The chart
  refuses autoscaling on an emptyDir, and `OTelCollectorBacklogStranded`
  says which pod to bring back.

`scripts/autoscale-check.sh` runs on kind in CI: it lowers the CPU target
until a third sampler takes traffic, raises it again, and places
force-sampled checkouts until well after the pod is gone. Every one must
be in Tempo with the spans of all three services.

| Scale-down from 3 to 2 samplers on kind, under load | Traces lost or incomplete |
| --- | --- |
| `drainSeconds: 0` (the check fails) | 7 of 81 |
| `drainSeconds: 45` (two runs) | 0 of 194 and 0 of 218 |

## Durable delivery

Every exporter that talks to a backend keeps its sending queue on disk and
retries without a deadline:

```yaml
extensions:
  file_storage/queue:
    directory: /var/lib/otelcol/queue     # a volume in compose, an emptyDir or a PVC in the chart
exporters:
  otlp/tempo:                             # and otlphttp/loki, in the samplers and gateways too
    sending_queue: { enabled: true, storage: file_storage/queue, queue_size: 5000 }
    retry_on_failure: { enabled: true, max_interval: 30s, max_elapsed_time: 0s }
```

The collector's defaults keep the queue in memory and give up on a batch
after 5 minutes of retries, so a Tempo or Loki outage longer than that
loses data, and a collector restart during any outage (an OOM kill, a
config rollout) loses the whole backlog. With the queue on disk, batches
wait for the backend; the queue size, not a timer, bounds what is kept,
and only when it is full are new batches refused
(`otelcol_exporter_enqueue_failed_*`).

`scripts/outage-check.sh` tests exactly that on the running stack: it
stops Tempo and Loki, places 8 force-sampled checkouts, waits until both
exporters report a backlog, **restarts every collector** with the
backends still down, starts the backends and requires all 8 traces in
Tempo (across all three services) and their log lines in Loki. CI runs it
for both collector topologies. With the previous in-memory config the same
script fails: the restart empties the queue and the traces never arrive.

Retrying forever changes what an outage looks like: the exporter no longer
reports send failures, it just stops sending. So two alerts watch the
queue instead: `OTelCollectorExportStalled` (ticket) when an exporter has
a backlog and has delivered nothing for 5 minutes, and
`OTelCollectorExportQueueNearlyFull` (page) above 80% of capacity, before
data is dropped. The pipeline dashboard shows *Export queue fill* and
*sent / dropped by a full queue* per exporter.

What it does not cover: spans still inside the tail sampler's 10s
`decision_wait` live in memory, and so do traces in flight from a gateway
to a sampler (the `loadbalancing` exporter's queue), so a crash loses up
to ~10 seconds of traces.

### Surviving the pod, not just the container

On Kubernetes the chart's default emptyDir survives a container restart
(crash, OOM kill) but not the pod: a rollout, an eviction or a node drain
replaces the pod and the backlog goes with it. With

```bash
helm upgrade --install shop charts/otel-shop -n shop \
  --set collector.queueStorage.persistence.enabled=true \
  --set collector.queueStorage.persistence.size=2Gi     # storageClassName: default class
```

each collector tier (the single collector, or the gateways and samplers)
runs as a StatefulSet with a `volumeClaimTemplate` mounted at the queue
path, so a replacement pod mounts its predecessor's claim and sends what
it queued. The details that make that work:

- **One claim per pod, `ReadWriteOnce`.** Two collectors must never share
  a queue directory, which is why this is a StatefulSet and not a
  Deployment with one shared claim.
- **`fsGroup` = the collector's group, `fsGroupChangePolicy: OnRootMismatch`.**
  A fresh block volume's root belongs to root and the collector runs as
  UID 65532; the ownership is fixed once, not walked on every start.
- **`persistentVolumeClaimRetentionPolicy.whenScaled: Retain`.** Scaling
  samplers from 3 to 2 keeps `queue-...-sampler-2`, so scaling back up
  resumes its backlog instead of deleting it. `whenDeleted` is `Delete`
  unless `persistence.retainOnUninstall=true`.
- **`podManagementPolicy: Parallel`.** Collectors do not depend on each
  other, so they start and stop together instead of one by one.

`tools/configcheck` renders the chart with `helm template` and checks all
of that for the single and scale-out topologies and the kind values, and
that the check rejects the default emptyDir render. The kind CI job proves
it live: `outage-check.sh` deletes all four collector pods while Tempo and
Loki are scaled to zero, waits for the replacements, and requires all 8
checkouts to reach Tempo and Loki. With the emptyDir the same run loses
them.

## Instrumentation overhead

`BenchmarkInstrumentationOverhead` (`internal/e2e`) runs the three real
services over loopback HTTP twice: with no-op OpenTelemetry providers, and
with the production SDK pipeline (batch span processor, periodic metric
reader, batch OTLP logs, route-labelled HTTP metrics, propagation) whose
exporters discard, so the network is not measured. Median of 5 runs on a 4 vCPU
Xeon VM, Go 1.26:

| Request | Spans | No-op | SDK | Added per request | Allocations |
| --- | --- | --- | --- | --- | --- |
| `POST /api/checkout` (3 services) | 8 | 318 µs | 441 µs | +123 µs | 615 -> 684 |
| `GET /api/products` (2 services) | 3 | 155 µs | 230 µs | +75 µs | 269 -> 298 |

The cost is roughly 15-25 µs and ~10 allocations per span including its
metrics, which is large next to an in-memory loopback request but small
next to any real network hop or database call. If it mattered, the levers
are head sampling (`TRACE_SAMPLE_RATIO`) on the services, which skips span
recording entirely, and fewer metric attributes.

```bash
go test ./internal/e2e -run '^$' -bench InstrumentationOverhead -benchmem -count 5
```

## SLOs and alerting

| SLO | Objective | SLI |
| --- | --- | --- |
| `storefront-availability` | 99.5% | non-5xx share of storefront `/api/*` requests |
| `checkout-latency` | 99% | share of `POST /api/checkout` faster than 300 ms (`le="0.3"` bucket) |

| Alert | Severity | Condition |
| --- | --- | --- |
| `SLOBurnRateCritical` | page | burn > 14.4x over 1h and 5m, or > 6x over 6h and 30m |
| `SLOBurnRateWarning` | ticket | burn > 3x over 1d and 2h, or > 1x over 3d and 6h |
| `Watchdog` | none | always fires; the heartbeat for the [dead man's switch](#dead-mans-switch) |
| `ShopServiceTelemetryMissing` | page | a service that reported 10 min ago has gone silent |
| `PaymentDeclineRateHigh` | ticket | > 15% of orders declined for 10 min |
| `CatalogStockLow` | ticket | a product under 10 units for 5 min |
| `OTelCollectorExportFailures` | ticket | an exporter gave up on data (a permanent error) |
| `OTelCollectorExportStalled` | ticket | an exporter has a backlog and delivered nothing for 5 min (backend down; data is buffered on disk) |
| `OTelCollectorExportQueueNearlyFull` | page | an exporter's sending queue is over 80% full for 2 min; when full, new data is dropped |
| `OTelCollectorBacklogStranded` | ticket | a collector pod has been gone for 15 min and left unsent batches in its on-disk queue (Kubernetes) |
| `OTelCollectorRefusingData` | page | the collector is rejecting telemetry |
| `OTelCollectorTailSamplingDroppedEarly` | ticket | the tail sampler evicts traces before deciding |
| `OTelCollectorTraceAffinityBroken` | ticket | over half of service-graph edges expire unpaired for 15 min (scale-out routing is splitting traces) |
| `OTelCollectorLoadBalancerNoBackends` | page | a gateway resolves no sampler for 2 min, so traces are dropped |
| `ShopErrorLogBurst` (Loki) | ticket | a service logs > 10 ERROR records in 5 min, for 1 min |
| `ShopHandlerPanic` (Loki) | page | any recovered handler panic in the last 5 min |

The rules are generated from one SLO table (`scripts/gen_slo_rules.py`)
so the 7 windows x 2 SLOs cannot drift apart. Alertmanager routes pages and
tickets separately and inhibits a ticket when the same SLO is already
paging; the same rule means a `ShopHandlerPanic` page silences the
`ShopErrorLogBurst` ticket for the same service. Runbooks:
[docs/runbooks.md](docs/runbooks.md).

### Log-based alerts (Loki ruler)

Some failures never reach an SLO: a retried call that eventually works, a
failed stock release, a panic in a handler the load generator rarely hits.
They do show up in logs, so `deploy/loki/rules/shop-logs.rules.yml` holds
LogQL rules that the Loki ruler evaluates every 15 s:

- `ShopErrorLogBurst`: `count_over_time({service_namespace="shop"} | severity_number >= 17 [5m]) > 10`
  per service. OTLP severity is structured metadata, so the filter runs
  after the stream selector and needs no extra index labels.
- `ShopHandlerPanic`: any line matching the message the HTTP server's
  recoverer logs (`httpserver.PanicLogMessage`; a test ties the two).
- `shop:log_records:rate1m`: log records per second by service and
  severity, remote-written to Prometheus (`--web.enable-remote-write-receiver`)
  so the overview dashboard can graph it next to the RED metrics with
  Prometheus retention.

Alerts carry `source="loki"` and the same `severity`/`runbook_url`
conventions as the Prometheus rules, so Alertmanager routes them the same
way. The overview dashboard's *Logs and alerts* row lists firing alerts
from both rulers for the selected service:

![Logs and alerts row: log rate by severity and the firing LogQL alert](docs/images/logs-and-alerts.png)

On Kubernetes the chart ships the same file as a ConfigMap labelled
`loki_rule` for the Loki chart's rules sidecar (`lokiRules.*` values).

### Dead man's switch

Every alert above depends on Prometheus evaluating it and Alertmanager
delivering it. If either dies, nothing fires, and that looks exactly like a
healthy system. So the `Watchdog` alert always fires, Alertmanager relays it
to the `deadman` service every 30 s, and `deadman` notifies its own webhook
when the heartbeats stop.

The obvious version, a timer reset by each webhook, is slow to notice a dead
Prometheus. Prometheus gives each alert an expiry 4 minutes ahead, so
Alertmanager keeps relaying the last Watchdog for that long after Prometheus
has died, and the timer only starts then. Here the rule is `vector(time())`
and puts its value in an `evaluated_at` annotation, and the switch goes by
the age of that evaluation. It also tells the two failures apart:

| Stopped | Noticed after | Reason given | With a plain webhook timer |
| --- | --- | --- | --- |
| Prometheus | 112 s | Prometheus has stopped evaluating | up to 7 min (4 min expiry + 3 min timeout) |
| Alertmanager | 180 s | heartbeats stopped arriving | 3 min |

Prometheus resends a firing alert once a minute, so the newest evaluation is
already up to about 70 s old when Prometheus stops; that is why the first
number is below the 3-minute timeout.

`scripts/deadman-check.sh` produces the measured column: it stops each service on
the running stack, requires the switch to notice within the timeout and to
give the right reason, and requires it to recover. CI runs it on every push.

- A failed notification is retried until it is delivered, a lasting silence
  is repeated every hour, and recovery sends a `resolved` message.
- The webhook URL is never logged or traced, since it usually holds a token.
- `deadman` reports telemetry like the other services, so
  `ShopServiceTelemetryMissing` pages if the switch itself goes away.
- It counts from startup, so a route that was never configured is noticed too.

It cannot report the loss of the machine or cluster it runs on. In
production run it somewhere else, or point the Watchdog route at a hosted
heartbeat service as well.

On Kubernetes the chart deploys `deadman`, but the Alertmanager route
belongs to kube-prometheus-stack: copy the `alertmanager.config` block from
`deploy/kind/kube-prometheus-stack.yaml`, or set
`services.deadman.enabled=false`. Without the route the switch reports, correctly,
that no heartbeat arrives.

## Testing

| Suite | What it proves | Where |
| --- | --- | --- |
| Cross-service tests | All three services over real HTTP with in-memory exporters: one connected trace with the right parent chain and remote parents, baggage reaches orders, stock is released when payment is declined, an injected fault becomes a 502 whose body carries the trace ID and whose spans are marked as errors, logs on stdout and OTLP carry that trace ID, an injected catalog panic is recovered, logged with the trace ID and leaves stock untouched, metrics are labelled by route and probes are not counted, `debug.force_sample` baggage marks every service's server span | `internal/e2e` |
| Unit tests | config parsing, fault injector, all-or-nothing reservations with no overselling under 200 concurrent reservations, JSON client error mapping, log fan-out and level filtering, graceful shutdown with readiness drain, open-loop load generator (mix, drops when saturated, percentiles), dead man's switch on a fake clock (6 h of steady heartbeats stay quiet, stale evaluations do not count, repeat, resolve, retry without leaking the webhook URL) | `internal/*` |
| Config tests | every PromQL expression in rules and dashboards parses and only queries metrics the stack emits; datasource cross-links resolve; collector pipelines are wired (single collector, gateway, and the sampler config merged the way the collector merges `--config` files); gateways route traces only by trace ID and run nothing that needs whole traces; every collector is discoverable by Prometheus in both compose topologies; kind runs the scale-out topology; tail sampling sits after spanmetrics and before Tempo with the four policies; exemplars come only from the post-sampling spanmetrics connector, SDK exemplars are off and dashboards read exemplars only from kept traces; dashboard RED queries exclude `/admin` routes; the SLO's `le` bucket exists in the services' histogram views; each alert's runbook anchor exists; the kind values wire the upstream charts to the chart (datasource UIDs, sidecar labels and namespaces, ruler paths and URLs, collector endpoints); `runAsNonRoot` is verifiable (numeric UID); the README lists every alert any ruler defines and documents every environment variable the services and collectors read; every backend exporter (single collector, gateway, merged sampler) queues on a `file_storage` extension and retries without a deadline, and the queue directory is a volume in both compose topologies (one per replica) and a size-capped emptyDir in the rendered chart; with persistence on (single, scale-out and the kind values, rendered by `helm template`) every collector is a StatefulSet with a `ReadWriteOnce` claim at the queue path, a matching `fsGroup` and claims kept on scale-down; the sampler autoscaler targets the sampler StatefulSet, owns its replica count and is refused without persistent queues, and samplers drain for longer than DNS, the resolver and `decision_wait` need; the Watchdog rule, its Alertmanager route (compose and kind) and the `deadman` service agree on names, address and timing | `tools/configcheck` |
| LogQL tests | every Loki rule and dashboard Loki query parses with Loki 3.6's parser; ruler rules are metric queries; stream selectors only use labels Loki indexes for OTLP; alerts have severity, `source="loki"` and a runbook anchor; the panic alert matches the message the server logs; dashboards only graph log series a recording rule produces | `tools/logqlcheck` |
| promtool | 18 rule test groups: fast burn pages after its `for`, slow burn only tickets, healthy traffic and non-API routes stay quiet, symptom and pipeline alerts fire and stay quiet, a backend outage tickets only for the exporter that stopped sending, the watchdog always fires with its evaluation time | `deploy/prometheus/tests` |
| Benchmarks | every benchmark runs one iteration in CI so it cannot rot | CI |
| Static checks | `promtool check`, `amtool check-config`, `loki -verify-config`, `otelcol validate`, `helm lint --strict`, `kubeconform` with CRD schemas, generated files up to date | CI |
| Kubernetes | kind cluster with kube-prometheus-stack, Tempo, Loki and the chart: PrometheusRules loaded by the operator, ServiceMonitor targets up, dashboards imported by the Grafana sidecar into their folder, LogQL rules loaded via the Loki sidecar, then the full smoke test through port-forwards, then the scale-out checks against 2 gateways and 2 samplers behind a headless Service, then the autoscaler check (2 to 3 to 2 samplers under load, no trace lost), then the outage test with every collector pod deleted mid-outage (queues on PVCs) | `scripts/kind-up.sh`, `scripts/kind-smoke.sh` |
| Smoke test | Boots the compose stack; a force-sampled checkout must appear as a trace spanning 3 services in Tempo, an unforced error trace must be kept by the tail sampler, as a log line with its trace ID in Loki, as metrics, service-graph edges and SLO series in Prometheus; all rules healthy; Loki ruler rules loaded and the log-derived series reaches Prometheus; Grafana provisioned, every datasource reaches its backend and the overview's Service variable lists the services; faults move the SLI; every exemplar's trace ID resolves in Tempo; an error burst and a panic each fire their LogQL alert into Alertmanager | `scripts/smoke.sh` (36 checks), run for both collector topologies; `scripts/scale-out-check.sh` |
| Outage test | Tempo and Loki down, 8 force-sampled checkouts, every collector restarted mid-outage (on kind: every collector pod deleted and replaced), backends back: all 8 traces (3 services each) reach Tempo and their logs reach Loki, and the backlog drains | `scripts/outage-check.sh`, run for both compose topologies and on kind |
| Dead man's switch test | Prometheus stopped, then Alertmanager stopped: each is noticed within the timeout with the right reason, and the switch recovers | `scripts/deadman-check.sh` (compose) |

```bash
go test -race ./...                                  # 48 tests (55 with subtests)
(cd tools/configcheck && go test ./...)              # 29 tests (helm on PATH)
(cd tools/logqlcheck && go test ./...)               # 3 tests
docker run --rm --entrypoint promtool -v $PWD/deploy/prometheus:/p -w /p/tests \
  prom/prometheus:v3.5.0 test rules slo_test.yml alerts_test.yml
```

## Design decisions

- **Collector as the only egress.** Services speak OTLP to one place;
  backends can change without redeploying them, and the collector adds
  memory limiting, batching, probe filtering and trace-derived metrics.
- **Prometheus scrapes the collector** (`prometheus` exporter with
  `resource_to_telemetry_conversion`) rather than receiving remote-write:
  labels like `service_name` come straight from OTel resource attributes,
  exemplars ride on OpenMetrics, and stale series expire after 2 minutes,
  which is what makes "service stopped reporting" detectable.
- **Route, not URL, everywhere.** Span names and the `http.route` label use
  the Go 1.22 mux pattern (`GET /orders/{id}`), keeping cardinality bounded.
  Client spans are named by method only for the same reason.
- **Business failures are not errors.** A declined payment (402) or out of
  stock (409) is a correct answer: spans are not marked as errors and the
  availability SLO does not spend budget on them. Only 5xx counts.
- **Compensation survives cancellation.** If payment fails, the reservation
  is released with `context.WithoutCancel`, so a client hanging up cannot
  leak stock.
- **Open-loop load.** The generator starts requests on schedule regardless
  of earlier ones, avoiding coordinated omission; when the in-flight cap is
  hit it counts drops instead of silently slowing down.
- **Sample after measuring.** Tail sampling runs in a second pipeline
  behind a `forward` connector, so RED metrics, service-graph edges and
  SLOs count 100% of requests while Tempo stores a fraction. Sampling
  before the connectors would silently scale every rate down.
- **Scale out by trace ID, not by replicas.** A collector that samples
  and derives metrics from traces is stateful per trace. The gateways are
  stateless and scale freely; trace affinity comes from consistent hashing
  of trace IDs onto samplers, and the service graph doubles as the check
  that affinity holds.
- **Buffer on disk, bound by size, alert on the queue.** A retry deadline
  drops data on a schedule that has nothing to do with how much room is
  left; a bounded on-disk queue keeps everything until it is actually full
  and survives restarts. The cost is that failures stop being failures and
  become backlog, so the alerts watch queue depth and delivery, not send
  errors.
- **Log alerts in the Loki ruler, not Grafana.** LogQL rules live in a file
  next to the Prometheus rules, are versioned, unit-checked with Loki's
  parser and shipped by the chart, and they reach the one Alertmanager
  with the same routing. Grafana-managed alerts would keep alert state in
  Grafana's database and route around Alertmanager.
- **Generated config, checked in CI.** SLO rules, dashboards, chart copies
  and the rendered manifests are generated; CI regenerates them and fails
  on any diff, so the checked-in files are always what the generators say.

## Repository layout

```
cmd/                 storefront, orders, catalog, loadgen, deadman
internal/            services, telemetry, httpserver, faults, config, deadman, e2e tests
deploy/              collector (single, gateway, sampler), prometheus (rules + tests), alertmanager,
                     tempo, loki (+ ruler rules), grafana (provisioning + dashboards), k8s,
                     kind (values for the upstream charts)
charts/otel-shop     Helm chart
tools/configcheck    config validation tests (own module: Prometheus deps)
tools/logqlcheck     LogQL validation tests (own module: Loki pins an older Prometheus)
scripts/             generators, smoke tests (compose, kind, scale-out, autoscale, outage, deadman), kind install, local image build
docs/runbooks.md     one section per alert
```
