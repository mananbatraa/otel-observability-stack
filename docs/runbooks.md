# Runbooks

Every alert in `deploy/prometheus/rules/` (metric alerts, evaluated by
Prometheus) and `deploy/loki/rules/` (LogQL alerts, evaluated by the Loki
ruler, label `source="loki"`) links to a section here. Each
section says what the alert means, how to confirm it, and what to do. The
Grafana dashboards referenced are provisioned in the `OTel Stack` folder.

## storefront-availability

**SLO:** 99.5% of storefront `/api/*` requests return a non-5xx response
over 30 days (error budget 0.5%).

`SLOBurnRateCritical` (page) means the budget is burning at 14.4x (2% of
the monthly budget in 1 hour) or 6x (5% in 6 hours). `SLOBurnRateWarning`
(ticket) means 3x over a day or 1x over three days.

1. Open **SLOs & error budgets**, pick `storefront-availability`, and check
   which windows are above their thresholds: a fast burn shows in 5m/1h, a
   slow leak only in 1d/3d.
2. Open **Shop services overview** for `storefront`. The *Error ratio by
   route* panel shows which route fails; *Responses by status code*
   separates 500 (storefront itself) from 502 (a dependency).
3. For 502s, switch the service variable to `orders` and `catalog` to find
   the failing hop, or open the *Service graph* panel.
4. Click an exemplar on the latency panel, or search Tempo for
   `{ status = error && resource.service.name = "storefront" }`, to get a
   failing trace. Each span links to its logs in Loki.
5. If faults were injected for a demo, clear them:
   `curl -X PUT localhost:8080/admin/faults -d '{"error_rate":0,"latency_ms":0}'`
   (and on `:8081`, `:8082`).

## checkout-latency

**SLO:** 99% of `POST /api/checkout` requests complete in under 300ms
(error budget 1%). Slow requests are counted from the histogram as
`count - bucket{le="0.3"}`, so `0.3` must stay a bucket boundary in
`internal/telemetry/views.go` (a test enforces this).

1. On **Shop services overview** (`storefront`), compare *p95 latency by
   route* with *Outgoing call p95 by peer*: if `orders` is slow too, move
   down the chain.
2. *Payment gateway p95 by result* isolates the third-party payment call.
3. Open a slow exemplar trace: the widest span is the bottleneck.
   Injected latency shows up as a `fault.latency` span event.

## watchdog

`Watchdog` (severity `none`) always fires and needs no action. It is the
heartbeat for the dead man's switch, so what matters is its absence.

If the **deadman** service notified you ("Alerting is down"), assume no other
alert will arrive until this is fixed, and watch the dashboards meanwhile.

1. `curl localhost:8083/status`: `reason` names the broken hop, and
   `last_evaluation` and `last_heartbeat` say when each side last worked.
2. *Prometheus has stopped evaluating rules or cannot reach Alertmanager*:
   check that Prometheus is up, that `/alerts` lists Watchdog as firing, and
   `prometheus_notifications_errors_total`.
3. *Heartbeats stopped arriving*: check that Alertmanager is up and its log
   for `Notify for alerts failed` with `receiver=deadman`. If Prometheus has
   also been down for more than about 4 minutes, start with step 2.
4. *No heartbeat has arrived since startup*: Alertmanager has no route for
   `alertname="Watchdog"`, or its webhook URL is wrong.

## service-telemetry-missing

`ShopServiceTelemetryMissing` (page): a service reported metrics 10 minutes
ago and has stopped. Either it is down or it cannot reach the collector.

1. `docker compose ps` / `kubectl get pods -l app.kubernetes.io/name=<service>`.
2. If it is running, check its stdout logs for `opentelemetry error`
   (export failures are logged there) and that `OTEL_EXPORTER_OTLP_ENDPOINT`
   points at the collector.
3. Check **Telemetry pipeline** for refused data at the collector.

## payment-decline-rate-high

`PaymentDeclineRateHigh` (ticket): more than 15% of orders were declined by
the payment gateway for 10 minutes (with at least a trickle of traffic).
Usually a provider problem or a fraud rule change, not our code.

1. **Shop services overview** -> *Orders by outcome* and *Payment gateway
   p95 by result*.
2. Loki: `{service_name="orders"} | detected_level="warn" |= "payment declined"`.
3. In the demo the rate is `PAYMENT_DECLINE_RATE` on the orders service.

## catalog-stock-low

`CatalogStockLow` (ticket): a product stayed below 10 units for 5 minutes.
Checkouts for it will soon fail with 409 (which does not spend the
availability budget, but loses sales). The demo restocks every
`RESTOCK_INTERVAL`; in a real shop this is a purchasing signal.

## otel-collector-export-failures

`OTelCollectorExportFailures` (ticket): the collector gave up on data for
a backend (the `exporter` label says which) and dropped it. The Tempo and
Loki exporters retry transient errors without a deadline, so for them this
means a permanent error (a 4xx such as an oversized or malformed batch); an
outage shows up as `OTelCollectorExportStalled` instead.

1. **Telemetry pipeline** -> *failed* series and *Exporter queue size*.
2. Collector logs: `docker compose logs otel-collector | grep -i "exporting failed"`.
3. Check the backend (`tempo:3200/ready`, `loki:3100/ready`).

## otel-collector-export-stalled

`OTelCollectorExportStalled` (ticket): an exporter has a backlog and has
delivered nothing for 5 minutes, almost always because its backend (the
`exporter` label: `otlp/tempo` or `otlphttp/loki`) is down or unreachable.
Nothing is lost yet: batches wait in the on-disk queue
(`file_storage/queue`, `/var/lib/otelcol/queue`) and are retried with
backoff (up to 30s apart) until the backend answers, and they survive a
collector restart.

1. **Telemetry pipeline** -> *Export queue fill*: which exporter, how fast
   it is filling.
2. Check the backend (`tempo:3200/ready`, `loki:3100/ready`) and its logs.
3. Do not delete the collector's queue volume: it is the backlog. Once the
   backend is back the queue drains on its own (watch *sent* recover).

## otel-collector-export-queue-nearly-full

`OTelCollectorExportQueueNearlyFull` (page): an exporter's on-disk queue
is over 80% of its 5000 batches. When it is full new batches are refused
(`otelcol_exporter_enqueue_failed_*`) and that telemetry is lost.

1. Fix the backend first (see `OTelCollectorExportStalled`).
2. To buy time, lower what is sent: `TAIL_SAMPLING_PERCENT` for traces.
3. Raising `queue_size` needs disk: in Kubernetes the queue is an emptyDir
   capped at `collector.queueStorage.sizeLimit` (the pod is evicted above
   it).

## otel-collector-backlog-stranded

`OTelCollectorBacklogStranded` (ticket, Kubernetes only): a collector pod
went away with unsent batches in its on-disk queue and no pod of that name
has come back for 15 minutes. The usual cause is a scale-down (the
autoscaler, or a lower `collector.scaleOut.samplers`) while Tempo was down.

With `collector.queueStorage.persistence.enabled` nothing is lost yet: the
batches are on the claim `queue-<pod>`, and only a pod with the same name
mounts it. Without it the backlog went with the pod.

1. Fix the backend first if it is still down (`OTelCollectorExportStalled`).
2. Bring the pod back. For `...-sampler-3` that means at least 4 samplers:
   `kubectl -n shop patch hpa otel-shop-collector-sampler --type=merge -p '{"spec":{"minReplicas":4}}'`,
   or raise `collector.scaleOut.samplers` without the autoscaler.
3. Wait until *Export queue fill* is back to zero, then undo step 2.
4. Delete a claim only once you accept losing what is on it. The alert
   stops by itself 12 hours after the pod went away, even if the claim
   still holds data.

## otel-collector-refusing-data

`OTelCollectorRefusingData` (page): the collector rejects incoming data,
almost always because the `memory_limiter` is over its limit. Services are
losing telemetry right now.

1. **Telemetry pipeline** -> *Collector memory* and *refused*.
2. Raise the collector's memory limit together with `GOMEMLIMIT`. Scaling
   out needs a two-tier setup (a `loadbalancing` exporter routing by trace
   ID in front of the tail samplers), because tail sampling only works when
   one collector sees every span of a trace.
3. Reduce load: lower `TRACE_SAMPLE_RATIO` on the services.

## otel-collector-tail-sampling-dropped-early

`OTelCollectorTailSamplingDroppedEarly` (ticket): the `tail_sampling`
processor holds at most `num_traces` traces in memory while it waits
`decision_wait` for their spans. When traffic exceeds
`num_traces / decision_wait` new traces per second, the oldest traces are
evicted before a decision and are lost, errors included.

1. **Telemetry pipeline** -> *Tail sampling* row: *Traces held in memory*
   at its ceiling and *dropped before decision* above zero confirm it.
2. Raise `num_traces` (memory grows roughly linearly) or shorten
   `decision_wait` if traces finish well inside it (check p99 latency).
3. If the collector is also near its memory limit, scale out: the chart's
   `collector.scaleOut` (gateways with a trace-ID `loadbalancing` exporter
   in front of N samplers) splits traces, and memory, across samplers.

## otel-collector-trace-affinity-broken

`OTelCollectorTraceAffinityBroken` (ticket): more than half of the edges
the `servicegraph` connector opens expire before their other half (the
client span of a call, or its server span) arrives. With one collector,
or gateways routing by trace ID, that share stays around 10-15% (root
spans from uninstrumented clients, batches that straddle the 5s store
TTL). A high share means one trace's spans are spread over several
collectors, so every sampler decides on fragments: errors in one fragment
do not keep the rest, and service-graph edges go missing.

1. **Telemetry pipeline** -> *Scale-out* row: are spans reaching the
   samplers only through the gateways (`receiver="otlp/loadbalanced"`)?
   A sampler that also takes `otlp` traffic directly means a service is
   pointed at the samplers instead of the gateways.
2. Check the gateway config: `routing_key` must be `traceID`, and every
   gateway must resolve the same sampler set (*Sampler backends per
   gateway*). A gateway with a stale DNS answer routes differently.
3. A rollout of the samplers reshuffles part of the hash ring for a few
   seconds; the alert waits 15 minutes so that does not trigger it.

## otel-collector-load-balancer-no-backends

`OTelCollectorLoadBalancerNoBackends` (page): a gateway's `loadbalancing`
exporter resolved zero sampler endpoints, so it drops every trace it
receives (metrics and logs are unaffected; they do not go through the
samplers).

1. `kubectl -n shop get endpoints otel-shop-collector-sampler`: no
   addresses means no sampler pod is Ready (check its events and logs).
2. If samplers are Ready, the gateway's `SAMPLER_HOSTNAME` must be the
   headless Service's name; a ClusterIP Service resolves to one virtual IP
   and silently disables trace-ID routing, so it must stay headless.
3. Recovery is automatic: the resolver re-queries DNS every 5 seconds.

## shop-error-log-burst

`ShopErrorLogBurst` (ticket, Loki ruler): one service wrote more than 10
ERROR records (OTLP `severity_number >= 17`) in 5 minutes, for at least a
minute. It catches failures that never reach the SLOs: retried calls,
failed stock releases, errors in background work.

1. **Shop services overview** for the service: *Log records by severity*
   shows when the burst started; the *Logs* panel (level `error`) shows
   the messages.
2. Expand a line and follow **View trace** (the record's `trace_id`) to see
   which call failed and in which service the error started.
3. Open the query in Explore (Loki) and use the *Patterns* tab to see
   which message dominates, or narrow with
   `{service_name="orders"} | severity_number >= 17 |= "reserve stock"`.
4. If the SLO alerts are firing too, follow
   [storefront-availability](#storefront-availability) instead; this alert
   is the earlier, noisier signal.

## shop-handler-panic

`ShopHandlerPanic` (page, Loki ruler): a request handler panicked. The
server recovered (the client got a 500 with a `trace_id`, the process kept
running), but a panic is always a bug and the handler may have left state
half-updated (a stock reservation without its order, for example).

1. Find the record: `{service_name="catalog"} |= "handler panic"` in
   Explore (Loki). Its `error` attribute holds the panic value and `path`
   the request path; **View trace** opens the request.
2. Check the trace for side effects that happened before the panic and
   reconcile them (release stock reserved for an order that was not
   placed).
3. A demo can trigger one with
   `curl -X PUT localhost:8082/admin/faults -d '{"panic_rate":1}'`; reset
   with `-d '{"panic_rate":0}'`.
