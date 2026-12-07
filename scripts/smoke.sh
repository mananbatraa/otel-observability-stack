#!/usr/bin/env bash
# End-to-end check of the running compose stack: one checkout must show up
# as a trace in Tempo (spanning all three services), as correlated logs in
# Loki, and as metrics + SLO recording rules in Prometheus; Grafana must
# have its datasources and dashboards; injected faults must move the SLI.
#
#   docker compose up -d && ./scripts/smoke.sh
set -euo pipefail

STOREFRONT=${STOREFRONT:-http://localhost:8080}
TEMPO=${TEMPO:-http://localhost:3200}
LOKI=${LOKI:-http://localhost:3100}
PROM=${PROM:-http://localhost:9090}
GRAFANA=${GRAFANA:-http://localhost:3000}
TIMEOUT=${TIMEOUT:-180}

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok   $*"; }

# retry <description> <command...>: run until it succeeds or TIMEOUT passes.
retry() {
  local what=$1; shift
  local deadline=$((SECONDS + TIMEOUT))
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || fail "$what (timed out after ${TIMEOUT}s)"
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

# Clear any faults left over from a previous run.
for port in 8080 8081 8082; do
  curl -fsS -X PUT "http://localhost:$port/admin/faults" -d '{"error_rate":0,"latency_ms":0}' >/dev/null
done

# --- one checkout -> one trace across all services ----------------------
order=""
for _ in $(seq 1 10); do
  order=$(curl -sS -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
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
retry "trace $trace_id in Tempo spans storefront, orders and catalog" has_all_services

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

grafana_ready() {
  curl -fsS "$GRAFANA/api/datasources" | json '{"prometheus","tempo","loki","alertmanager"} <= {x["uid"] for x in d} or sys.exit(1)' &&
  curl -fsS "$GRAFANA/api/search?type=dash-db" | json '{"shop-overview","shop-slo","otel-pipeline"} <= {x["uid"] for x in d} or sys.exit(1)'
}
retry "Grafana has datasources and dashboards" grafana_ready

# --- injected faults show up in the SLI ------------------------------------
curl -fsS -X PUT localhost:8082/admin/faults -d '{"error_rate":1}' >/dev/null
for _ in $(seq 1 20); do
  curl -s -o /dev/null -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
    -d '{"customer_id":"smoke-fault","items":[{"product_id":"sku-mug","quantity":1}]}'
done
status=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
  -d '{"customer_id":"smoke-fault","items":[{"product_id":"sku-mug","quantity":1}]}')
[[ "$status" == 502 ]] || fail "expected 502 with catalog faults, got $status"
pass "catalog fault surfaces as 502 at the storefront"
retry "5xx responses reach Prometheus" prom_has 'http_server_request_duration_seconds_count{service_name="storefront",http_response_status_code="502"} > 0'
retry "availability SLI reports errors" prom_has 'slo:sli_error:ratio_rate5m{slo="storefront-availability"} > 0'
curl -fsS -X PUT localhost:8082/admin/faults -d '{"error_rate":0}' >/dev/null

echo "smoke test passed"
