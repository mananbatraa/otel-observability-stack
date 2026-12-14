#!/usr/bin/env bash
# Durable delivery, end to end: take Tempo and Loki down, place checkouts,
# restart every collector while the backends are still down, bring the
# backends back, and require every one of those checkouts to arrive: the
# trace (spanning all three services) in Tempo and its log line in Loki.
#
# It passes only because the Tempo and Loki exporters queue on disk
# (file_storage/queue on a volume) and retry without a deadline. With the
# exporter defaults (in-memory queue, 5-minute retry budget) the restart
# empties the queue and every checkout below is lost.
#
#   docker compose up -d && ./scripts/outage-check.sh
#   COMPOSE_FILE=docker-compose.yml:docker-compose.scale-out.yml ./scripts/outage-check.sh
set -euo pipefail

STOREFRONT=${STOREFRONT:-http://localhost:8080}
TEMPO=${TEMPO:-http://localhost:3200}
LOKI=${LOKI:-http://localhost:3100}
PROM=${PROM:-http://localhost:9090}
TIMEOUT=${TIMEOUT:-180}
COUNT=${COUNT:-8}

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok   $*"; }
retry() {
  local what=$1; shift
  local deadline=$((SECONDS + TIMEOUT))
  until "$@" >/dev/null 2>&1; do
    if ((SECONDS >= deadline)); then
      "$@" >&2 || true
      fail "$what (timed out after ${TIMEOUT}s)"
    fi
    sleep 3
  done
  pass "$what"
}
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }
prom_true() {
  curl -fsS -G "$PROM/api/v1/query" --data-urlencode "query=$1" | json 'len(d["data"]["result"]) > 0 or sys.exit(1)'
}

backends_up() {
  docker compose start tempo loki >/dev/null 2>&1 || true
}
# Never leave the stack without its backends, whatever happens below.
trap backends_up EXIT

collectors=$(docker compose ps --services | grep '^otel-collector' | xargs)
[[ -n "$collectors" ]] || fail "no otel-collector services running"

retry "storefront is ready" curl -fsS "$STOREFRONT/readyz"
retry "tempo is ready" curl -fsS "$TEMPO/ready"
retry "loki is ready" curl -fsS "$LOKI/ready"
retry "prometheus is ready" curl -fsS "$PROM/-/ready"

docker compose stop tempo loki >/dev/null
pass "stopped tempo and loki"

trace_ids=()
attempts=0
while ((${#trace_ids[@]} < COUNT)); do
  ((attempts++ < COUNT * 4)) || fail "only ${#trace_ids[@]} of $COUNT checkouts succeeded"
  order=$(curl -sS -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
    -H 'baggage: debug.force_sample=true' \
    -d '{"customer_id":"outage-check","items":[{"product_id":"sku-filter","quantity":1}]}') || continue
  echo "$order" | grep -q '"status":"placed"' || continue   # a random decline
  trace_ids+=("$(echo "$order" | json 'd["trace_id"]')")
done
pass "placed $COUNT force-sampled checkouts while the backends are down"

# Tail sampling holds a trace in memory for decision_wait (10s) before it
# is exported; only then is it in the exporter's queue.
sleep 20
retry "otlp/tempo has a backlog" prom_true 'max(otelcol_exporter_queue_size{exporter="otlp/tempo"}) > 0'
retry "otlphttp/loki has a backlog" prom_true 'max(otelcol_exporter_queue_size{exporter="otlphttp/loki"}) > 0'

# shellcheck disable=SC2086 # one word per service
docker compose restart $collectors >/dev/null
pass "restarted $collectors with the backends still down"
sleep 15   # the restarted collectors reload their queues and keep retrying

docker compose start tempo loki >/dev/null
pass "started tempo and loki"
retry "tempo is ready again" curl -fsS "$TEMPO/ready"
retry "loki is ready again" curl -fsS "$LOKI/ready"

trace_complete() {
  curl -fsS "$TEMPO/api/traces/$1" | python3 -c '
import json, sys
d = json.load(sys.stdin)
names = set()
for b in d.get("batches") or d.get("resourceSpans") or []:
    for a in b["resource"]["attributes"]:
        if a["key"] == "service.name":
            names.add(a["value"]["stringValue"])
sys.exit(0 if {"storefront", "orders", "catalog"} <= names else 1)'
}
loki_has_trace() {
  curl -fsS -G "$LOKI/loki/api/v1/query_range" \
    --data-urlencode "query={service_name=\"orders\"} | trace_id=\"$1\"" \
    --data-urlencode "since=30m" | json 'len(d["data"]["result"]) > 0 or sys.exit(1)'
}
for id in "${trace_ids[@]}"; do
  retry "trace $id reached Tempo across 3 services" trace_complete "$id"
done
for id in "${trace_ids[@]}"; do
  retry "orders log for trace $id reached Loki" loki_has_trace "$id"
done
retry "the backlog drained" prom_true \
  'max(otelcol_exporter_queue_size{exporter=~"otlp/tempo|otlphttp/loki"}) < 50'

echo "outage check: all $COUNT checkouts survived a backend outage and a collector restart"
