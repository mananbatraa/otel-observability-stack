#!/usr/bin/env bash
# End-to-end check of the running compose stack: one checkout must show up
# as a trace in Tempo (spanning all three services), as correlated logs in
# Loki, and as metrics + SLO recording rules in Prometheus; Grafana must
# have its datasources and dashboards; injected faults must move the SLI;
# injected errors and panics must fire the Loki (LogQL) alerts and reach
# Alertmanager; every exemplar must link to a trace Tempo stored.
#
#   docker compose up -d && ./scripts/smoke.sh
set -euo pipefail

STOREFRONT=${STOREFRONT:-http://localhost:8080}
TEMPO=${TEMPO:-http://localhost:3200}
LOKI=${LOKI:-http://localhost:3100}
PROM=${PROM:-http://localhost:9090}
GRAFANA=${GRAFANA:-http://localhost:3000}
ALERTMANAGER=${ALERTMANAGER:-http://localhost:9093}
DEADMAN=${DEADMAN:-http://localhost:8083}
TIMEOUT=${TIMEOUT:-180}

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok   $*"; }

# retry <description> <command...>: run until it succeeds or TIMEOUT passes.
retry() {
  local what=$1; shift
  local deadline=$((SECONDS + TIMEOUT))
  until "$@" >/dev/null 2>&1; do
    if ((SECONDS >= deadline)); then
      "$@" >&2 || true   # show the last answer, for the CI log
      fail "$what (timed out after ${TIMEOUT}s)"
    fi
    sleep 3
  done
  pass "$what"
}

json() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }

retry "storefront is ready" curl -fsS "$STOREFRONT/readyz"
retry "tempo is ready" curl -fsS "$TEMPO/ready"
retry "loki is ready" curl -fsS "$LOKI/ready"
retry "prometheus is ready" curl -fsS "$PROM/-/ready"
retry "grafana is healthy" curl -fsS "$GRAFANA/api/health"
retry "alertmanager is ready" curl -fsS "$ALERTMANAGER/-/ready"

# Clear any faults left over from a previous run.
for port in 8080 8081 8082; do
  curl -fsS -X PUT "http://localhost:$port/admin/faults" -d '{"error_rate":0,"latency_ms":0,"panic_rate":0}' >/dev/null
done

# --- one checkout -> one trace across all services ----------------------
order=""
for _ in $(seq 1 10); do
  # The collector tail-samples traces; baggage debug.force_sample=true asks
  # it to keep this one whatever the baseline percentage.
  order=$(curl -sS -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
    -H 'baggage: debug.force_sample=true' \
    -d '{"customer_id":"smoke-test","items":[{"product_id":"sku-filter","quantity":1}]}') || true
  if echo "$order" | grep -q '"status":"placed"'; then break; fi
  sleep 1   # a random payment decline is possible; try again
done
echo "$order" | grep -q '"status":"placed"' || fail "checkout did not succeed: $order"
trace_id=$(echo "$order" | json 'd["trace_id"]')
order_id=$(echo "$order" | json 'd["id"]')
pass "checkout placed order $order_id (trace $trace_id)"

trace_services() {
  curl -fsS "$TEMPO/api/traces/$trace_id" | python3 -c '
import json, sys
d = json.load(sys.stdin)
names = set()
for b in d.get("batches") or d.get("resourceSpans") or []:
    for a in b["resource"]["attributes"]:
        if a["key"] == "service.name":
            names.add(a["value"]["stringValue"])
print(" ".join(sorted(names)))'
}
has_all_services() { [[ "$(trace_services)" == *catalog*orders*storefront* ]]; }
retry "force-sampled trace $trace_id in Tempo spans storefront, orders and catalog" has_all_services

loki_has_trace() {
  curl -fsS -G "$LOKI/loki/api/v1/query_range" \
    --data-urlencode "query={service_name=\"orders\"} | trace_id=\"$trace_id\"" \
    --data-urlencode "since=15m" | json 'len(d["data"]["result"]) > 0 or sys.exit(1)'
}
retry "orders log line for the trace is in Loki (trace_id metadata)" loki_has_trace

prom_has() {
  curl -fsS -G "$PROM/api/v1/query" --data-urlencode "query=$1" | json 'len(d["data"]["result"]) > 0 or sys.exit(1)'
}
retry "Prometheus has route-labelled server metrics" prom_has 'http_server_request_duration_seconds_count{service_name="storefront",http_route="/api/checkout"}'
retry "Prometheus has business metrics" prom_has 'shop_orders_total{outcome="placed"}'
retry "Prometheus has service-graph edges" prom_has 'traces_service_graph_request_total{client="storefront",server="orders"}'
retry "SLO recording rules evaluate" prom_has 'slo:sli_error:ratio_rate5m{slo="storefront-availability"}'

rules_healthy() {
  curl -fsS "$PROM/api/v1/rules" | json '
all(r["health"] == "ok" for g in d["data"]["groups"] for r in g["rules"]) or sys.exit(1)'
}
retry "all Prometheus rules are healthy" rules_healthy

loki_rules_healthy() {
  curl -fsS "$LOKI/prometheus/api/v1/rules" | json '
(lambda rules: ({"shop:log_records:rate1m", "ShopErrorLogBurst", "ShopHandlerPanic"} <= {r["name"] for r in rules}
  and all(r["health"] == "ok" for r in rules)) or sys.exit(1))(
  [r for g in d["data"]["groups"] if g["name"] == "shop-logs" for r in g["rules"]])'
}
retry "Loki ruler loaded the shop-logs LogQL rules, all healthy" loki_rules_healthy
retry "log-derived recording rule reaches Prometheus (remote write)" prom_has 'shop:log_records:rate1m{service_name="orders",severity_text="INFO"}'

grafana_ready() {
  curl -fsS "$GRAFANA/api/datasources" | json '{"prometheus","tempo","loki","alertmanager"} <= {x["uid"] for x in d} or sys.exit(1)' &&
  curl -fsS "$GRAFANA/api/search?type=dash-db" | json '{"shop-overview","shop-slo","otel-pipeline"} <= {x["uid"] for x in d} or sys.exit(1)'
}
retry "Grafana has datasources and dashboards" grafana_ready

# The overview's Service variable must list the services, or every panel
# that filters on it shows "No data". Run its label_values() selector the
# way Grafana does, through the datasource proxy.
service_variable_lists_services() {
  local sel
  sel=$(curl -fsS "$GRAFANA/api/dashboards/uid/shop-overview" | json '
__import__("re").match(r"label_values\((.*), service_name\)",
  next(v for v in d["dashboard"]["templating"]["list"] if v["name"] == "service")["definition"]).group(1)') &&
  curl -fsS -G "$GRAFANA/api/datasources/proxy/uid/prometheus/api/v1/label/service_name/values" \
    --data-urlencode "match[]=$sel" | json '{"storefront","orders","catalog"} <= set(d["data"]) or sys.exit(1)'
}
retry "overview dashboard's Service variable lists storefront, orders and catalog" service_variable_lists_services
# ShopServiceTelemetryMissing compares this per-service count with 10m ago.
every_service_reports() {
  curl -fsS -G "$PROM/api/v1/query" --data-urlencode 'query=count by (service_name) (go_memory_used_bytes{service_namespace="shop"})' |
    json '{"storefront","orders","catalog","loadgen","deadman"} <= {r["metric"]["service_name"] for r in d["data"]["result"]} or sys.exit(1)'
}
retry "every service is visible to ShopServiceTelemetryMissing" every_service_reports
# Prometheus evaluates Watchdog, Alertmanager relays it, deadman hears it.
watchdog_heard() { curl -fsS "$DEADMAN/status" | json 'd if d["state"] == "healthy" else sys.exit(str(d))'; }
retry "dead man's switch receives Watchdog heartbeats" watchdog_heard

# Grafana can reach every backend through its datasources (not just that
# they are provisioned): the built-in health check where the plugin has
# one, the datasource proxy for Tempo, and Grafana's alerting API (the
# route its Alerting UI uses) for the external Alertmanager.
ds_health() {
  curl -fsS "$GRAFANA/api/datasources/uid/$1/health" | json 'd["status"] == "OK" or sys.exit(1)'
}
retry "Grafana datasource prometheus passes its health check" ds_health prometheus
retry "Grafana datasource loki passes its health check" ds_health loki
retry "Grafana reaches Tempo through its datasource proxy" curl -fsS "$GRAFANA/api/datasources/proxy/uid/tempo/api/echo"
am_via_grafana() {
  # Cluster status is "ready" for a gossiping Alertmanager and "disabled"
  # for the single replica prometheus-operator runs without a peer mesh.
  curl -fsS "$GRAFANA/api/alertmanager/alertmanager/api/v2/status" |
    json 'd["cluster"]["status"] in ("ready", "disabled") or sys.exit("cluster status: " + d["cluster"]["status"])'
}
retry "Grafana reaches Alertmanager through its alerting API" am_via_grafana

# --- injected faults show up in the SLI ------------------------------------
curl -fsS -X PUT localhost:8082/admin/faults -d '{"error_rate":1}' >/dev/null
for _ in $(seq 1 20); do
  curl -s -o /dev/null -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
    -d '{"customer_id":"smoke-fault","items":[{"product_id":"sku-mug","quantity":1}]}'
done
fault_body=$(mktemp)
status=$(curl -s -o "$fault_body" -w '%{http_code}' -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
  -d '{"customer_id":"smoke-fault","items":[{"product_id":"sku-mug","quantity":1}]}')
[[ "$status" == 502 ]] || fail "expected 502 with catalog faults, got $status"
pass "catalog fault surfaces as 502 at the storefront"
# Error traces are always kept by the tail sampler (policy "errors"), with
# no force flag: the trace ID from the 502 body must resolve in Tempo.
trace_id=$(json 'd["trace_id"]' <"$fault_body")
rm -f -- "$fault_body"
has_trace() { curl -fsS -o /dev/null "$TEMPO/api/traces/$trace_id"; }
retry "unforced error trace $trace_id was kept by the tail sampler" has_trace
retry "tail sampler reports kept and dropped traces" prom_has \
  'sum by (sampled) (otelcol_processor_tail_sampling_global_count_traces_sampled_total) > 0'
retry "tail sampler kept traces by the errors policy" prom_has \
  'otelcol_processor_tail_sampling_count_traces_sampled_total{policy="errors",sampled="true"} > 0' 
retry "5xx responses reach Prometheus" prom_has 'http_server_request_duration_seconds_count{service_name="storefront",http_response_status_code="502"} > 0'
retry "availability SLI reports errors" prom_has 'slo:sli_error:ratio_rate5m{slo="storefront-availability"} > 0'

# --- exemplars only link to stored traces -----------------------------------
# Latency panels draw exemplars as clickable trace links. They must come from
# the collector's post-sampling spanmetrics/exemplars connector: an exemplar
# recorded before tail sampling names a trace Tempo most likely dropped.
# exemplar_trace_ids <series selector>: unique trace IDs over the last 15 min.
exemplar_trace_ids() {
  curl -fsS -G "$PROM/api/v1/query_exemplars" --data-urlencode "query=$1" \
    --data-urlencode "start=$(($(date +%s) - 900))" --data-urlencode "end=$(date +%s)" | json '
" ".join(sorted({e["labels"]["trace_id"] for s in d["data"] for e in s["exemplars"] if "trace_id" in e["labels"]}))'
}
kept_exemplars() { [[ -n "$(exemplar_trace_ids 'traces_kept_duration_seconds_bucket{service_namespace="shop"}')" ]]; }
retry "Prometheus stores exemplars from kept traces" kept_exemplars
# Every shop exemplar, whatever metric carries it, opens a trace in Tempo
# (retried because a trace can take a moment to land after its exemplar).
exemplars_resolve() {
  local ids missing
  ids=$(exemplar_trace_ids '{__name__=~".+_bucket",service_namespace="shop"}')
  [[ -n "$ids" ]] || return 1
  missing=$(tr ' ' '\n' <<<"$ids" | xargs -P 8 -I{} sh -c \
    'curl -fsS -o /dev/null "$0/api/traces/$1" 2>/dev/null || echo "$1"' "$TEMPO" {})
  [[ -z "$missing" ]] || { echo "exemplar trace IDs not in Tempo: $missing"; return 1; }
}
retry "every exemplar's trace ID resolves in Tempo" exemplars_resolve
curl -fsS -X PUT localhost:8082/admin/faults -d '{"error_rate":0}' >/dev/null

# --- log-based alerts: Loki ruler -> Alertmanager ---------------------------
# alert_in_am <alertname> <service_name>: Alertmanager holds the alert.
alert_in_am() {
  curl -fsS -G "$ALERTMANAGER/api/v2/alerts" --data-urlencode "filter=alertname=\"$1\"" \
    --data-urlencode "filter=service_name=\"$2\"" | json 'len(d) > 0 or sys.exit(1)'
}
# The 21 failed checkouts above each logged an ERROR at the storefront.
retry "ShopErrorLogBurst (LogQL) fired for storefront and reached Alertmanager" alert_in_am ShopErrorLogBurst storefront

curl -fsS -X PUT localhost:8082/admin/faults -d '{"panic_rate":1}' >/dev/null
status=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
  -d '{"customer_id":"smoke-panic","items":[{"product_id":"sku-mug","quantity":1}]}')
curl -fsS -X PUT localhost:8082/admin/faults -d '{"panic_rate":0}' >/dev/null
[[ "$status" == 502 ]] || fail "expected 502 with a catalog panic, got $status"
pass "catalog panic is recovered and surfaces as 502 at the storefront"
retry "catalog is still healthy after the panic" curl -fsS localhost:8082/healthz
retry "ShopHandlerPanic (LogQL) fired for catalog and reached Alertmanager" alert_in_am ShopHandlerPanic catalog

echo "smoke test passed"
