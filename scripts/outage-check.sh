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
# On Kubernetes (PLATFORM=k8s, run by scripts/kind-smoke.sh) the backends
# are scaled to zero and every collector pod is deleted, not just restarted:
# the replacement pods must find the backlog on the same
# PersistentVolumeClaims (collector.queueStorage.persistence.enabled). With
# the default emptyDir the backlog goes with the pod and this check fails.
#
#   docker compose up -d && ./scripts/outage-check.sh
#   COMPOSE_FILE=docker-compose.yml:docker-compose.scale-out.yml ./scripts/outage-check.sh
#   PLATFORM=k8s ./scripts/outage-check.sh   # with the kind-smoke port-forwards up
set -euo pipefail

STOREFRONT=${STOREFRONT:-http://localhost:8080}
TEMPO=${TEMPO:-http://localhost:3200}
LOKI=${LOKI:-http://localhost:3100}
PROM=${PROM:-http://localhost:9090}
TIMEOUT=${TIMEOUT:-180}
COUNT=${COUNT:-8}
PLATFORM=${PLATFORM:-compose}
SHOP_NS=${SHOP_NS:-shop}
BACKEND_NS=${BACKEND_NS:-observability}
COLLECTORS='app.kubernetes.io/name in (otel-collector,otel-collector-sampler)'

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

case "$PLATFORM" in
  compose)
    collectors=$(docker compose ps --services | grep '^otel-collector' | xargs)
    [[ -n "$collectors" ]] || fail "no otel-collector services running"
    backends_down() { docker compose stop tempo loki >/dev/null; }
    backends_up() { docker compose start tempo loki >/dev/null; }
    # shellcheck disable=SC2086 # one word per service
    collectors_restart() { docker compose restart $collectors >/dev/null; }
    ;;
  k8s)
    collectors=$(kubectl -n "$SHOP_NS" get statefulset,deployment -l "$COLLECTORS" -o name | xargs)
    [[ -n "$collectors" ]] || fail "no collector workloads in namespace $SHOP_NS"
    backends_down() {
      kubectl -n "$BACKEND_NS" scale statefulset tempo loki --replicas=0 >/dev/null
      kubectl -n "$BACKEND_NS" wait --for=delete pod/tempo-0 pod/loki-0 --timeout=180s >/dev/null 2>&1 || true
    }
    backends_up() {
      kubectl -n "$BACKEND_NS" scale statefulset tempo loki --replicas=1 >/dev/null
      kubectl -n "$BACKEND_NS" rollout status statefulset/tempo --timeout=180s >/dev/null
      kubectl -n "$BACKEND_NS" rollout status statefulset/loki --timeout=180s >/dev/null
    }
    # The caller's port-forwards to Tempo and Loki went with their pods
    # (a forward to a deleted pod stays up but refuses connections), so
    # query the new pods through forwards of our own.
    reforward() {
      kubectl -n "$BACKEND_NS" port-forward svc/tempo 13200:3200 >/dev/null 2>&1 &
      forwards+=($!)
      kubectl -n "$BACKEND_NS" port-forward svc/loki 13100:3100 >/dev/null 2>&1 &
      forwards+=($!)
      TEMPO=http://localhost:13200
      LOKI=http://localhost:13100
    }
    # Delete the pods: a container restart keeps even an emptyDir, a new
    # pod keeps only what is on a PersistentVolumeClaim.
    collectors_restart() {
      local before after w
      before=$(kubectl -n "$SHOP_NS" get pods -l "$COLLECTORS" -o jsonpath='{.items[*].metadata.uid}')
      kubectl -n "$SHOP_NS" delete pod -l "$COLLECTORS" --wait=true >/dev/null
      for w in $collectors; do
        kubectl -n "$SHOP_NS" rollout status "$w" --timeout=180s >/dev/null
      done
      after=$(kubectl -n "$SHOP_NS" get pods -l "$COLLECTORS" -o jsonpath='{.items[*].metadata.uid}')
      for uid in $after; do
        [[ " $before " != *" $uid "* ]] || fail "collector pod $uid was not replaced"
      done
    }
    ;;
  *) fail "PLATFORM must be compose or k8s, not $PLATFORM" ;;
esac
# Never leave the stack without its backends, whatever happens below.
on_exit() {
  backends_up 2>/dev/null || true
  [[ ${#forwards[@]} -eq 0 ]] || kill "${forwards[@]}" 2>/dev/null || true
}
forwards=()
trap on_exit EXIT

retry "storefront is ready" curl -fsS "$STOREFRONT/readyz"
retry "tempo is ready" curl -fsS "$TEMPO/ready"
retry "loki is ready" curl -fsS "$LOKI/ready"
retry "prometheus is ready" curl -fsS "$PROM/-/ready"

backends_down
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

collectors_restart
if [[ "$PLATFORM" == k8s ]]; then
  pass "deleted every collector pod ($collectors) with the backends still down; replacements are ready"
else
  pass "restarted $collectors with the backends still down"
fi
sleep 15   # the restarted collectors reload their queues and keep retrying

backends_up
pass "started tempo and loki"
[[ "$PLATFORM" != k8s ]] || reforward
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

echo "outage check ($PLATFORM): all $COUNT checkouts survived a backend outage and a collector restart"
