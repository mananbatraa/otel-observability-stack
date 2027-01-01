#!/usr/bin/env bash
# The sampler autoscaler on a real cluster (scripts/kind-smoke.sh runs this
# with its port-forwards up): the HPA reads CPU, a low target adds a
# sampler that the gateways find and use, and a high one takes it away
# again while force-sampled checkouts keep coming. Every checkout placed
# during the scale-down must be in Tempo with the spans of all three
# services, and the removed sampler's queue claim must still exist.
#
# The last part depends on collector.scaleOut.drainSeconds: a gateway keeps
# sending to a removed sampler until DNS says otherwise, and the
# loadbalancing exporter does not re-route what it could not deliver.
# Force-sampled spans are kept by whichever sampler gets them, so a trace
# that is split by the ring change still arrives whole; a lost batch does not.
set -euo pipefail

STOREFRONT=${STOREFRONT:-http://localhost:8080}
TEMPO=${TEMPO:-http://localhost:3200}
PROM=${PROM:-http://localhost:9090}
TIMEOUT=${TIMEOUT:-300}
NS=${SHOP_NS:-shop}
NAME=${NAME:-otel-shop-collector-sampler}

k() { kubectl -n "$NS" "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok   $*"; }
retry() {
  local what=$1; shift
  local deadline=$((SECONDS + TIMEOUT))
  until "$@" >/dev/null 2>&1; do
    if ((SECONDS >= deadline)); then
      "$@" >&2 || true
      k describe hpa "$NAME" >&2 || true
      fail "$what (timed out after ${TIMEOUT}s)"
    fi
    sleep 3
  done
  pass "$what"
}
# at_least <promql> <n>
at_least() {
  curl -fsS -G "$PROM/api/v1/query" --data-urlencode "query=$1" | python3 -c "
import json, sys
r = json.load(sys.stdin)['data']['result']
v = float(r[0]['value'][1]) if r else 0
print(v, 'want >= $2')
sys.exit(0 if v >= $2 else 1)"
}
samplers_ready() {
  local n; n=$(k get statefulset "$NAME" -o jsonpath='{.status.readyReplicas}')
  echo "$n samplers ready, want $1"; [[ "$n" == "$1" ]]
}
hpa_reads_cpu() {
  [[ "$(k get hpa "$NAME" -o jsonpath='{.status.conditions[?(@.type=="ScalingActive")].status}')" == True ]]
}
set_hpa() { # <cpu target> <scale-down stabilization seconds>
  k patch hpa "$NAME" --type=json -p "[
    {\"op\":\"replace\",\"path\":\"/spec/metrics/0/resource/target/averageUtilization\",\"value\":$1},
    {\"op\":\"replace\",\"path\":\"/spec/behavior/scaleDown/stabilizationWindowSeconds\",\"value\":$2}]" >/dev/null
}

min=$(k get hpa "$NAME" -o jsonpath='{.spec.minReplicas}')
max=$(k get hpa "$NAME" -o jsonpath='{.spec.maxReplicas}')
target=$(k get hpa "$NAME" -o jsonpath='{.spec.metrics[0].resource.target.averageUtilization}')
window=$(k get hpa "$NAME" -o jsonpath='{.spec.behavior.scaleDown.stabilizationWindowSeconds}')
gateways=$(k get pods -l app.kubernetes.io/name=otel-collector --no-headers | wc -l)
((max == min + 1)) || fail "this check removes one sampler: it needs maxSamplers = minSamplers + 1, not $min..$max"
removed="$NAME-$min"   # a StatefulSet removes the highest ordinal
tmp=$(mktemp -d)
placer=
on_exit() {
  [[ -z "$placer" ]] || kill "$placer" 2>/dev/null || true
  set_hpa "$target" "$window" || true
  rm -rf "$tmp"
}
trap on_exit EXIT

retry "the HPA reads the samplers' CPU from metrics-server" hpa_reads_cpu
retry "$min samplers to start with" samplers_ready "$min"

set_hpa 1 "$window"
retry "a CPU target below the load scales the samplers to $max" samplers_ready "$max"
retry "all $gateways gateways resolved all $max samplers" at_least \
  "count(otelcol_loadbalancer_num_backends >= $max)" "$gateways"
retry "the new sampler takes its share of traces" at_least \
  "sum(rate(otelcol_receiver_accepted_spans_total{pod=\"$removed\",receiver=\"otlp/loadbalanced\"}[1m])) > 0" 0.01

# Place checkouts from before the scale-down until well after the pod is gone.
place() {
  while [[ ! -e "$tmp/stop" ]]; do
    curl -sS -m 10 -X POST "$STOREFRONT/api/checkout" -H 'Content-Type: application/json' \
      -H 'baggage: debug.force_sample=true' \
      -d '{"customer_id":"autoscale-check","items":[{"product_id":"sku-filter","quantity":1}]}' 2>/dev/null |
      python3 -c '
import json, sys
try: d = json.load(sys.stdin)
except ValueError: sys.exit()
if d.get("status") == "placed": print(d["trace_id"])' >>"$tmp/ids" || true
    sleep 0.3
  done
}
place & placer=$!
sleep 5
set_hpa "$target" 0
pod_terminating() { [[ -n "$(k get pod "$removed" -o jsonpath='{.metadata.deletionTimestamp}')" ]]; }
pod_gone() { ! k get pod "$removed"; }
retry "a CPU target above the load removes $removed" pod_terminating
retry "$removed is gone" pod_gone
sleep 15
touch "$tmp/stop"; wait "$placer" || true; placer=
samplers_ready "$min" || fail "expected $min samplers after the scale-down"

total=$(wc -l <"$tmp/ids")
((total >= 50)) || fail "only $total checkouts placed during the scale-down; too few to prove anything"
all_complete() {
  python3 - "$TEMPO" "$tmp/ids" <<'PY'
import json, sys, urllib.request
tempo, path = sys.argv[1:]
ids, missing = open(path).read().split(), []
for i in ids:
    try:
        with urllib.request.urlopen(f"{tempo}/api/traces/{i}", timeout=10) as r:
            d = json.load(r)
    except OSError:
        d = {}
    names = {a["value"].get("stringValue") for b in d.get("batches") or d.get("resourceSpans") or []
             for a in b["resource"]["attributes"] if a["key"] == "service.name"}
    if not {"storefront", "orders", "catalog"} <= names:
        missing.append(f"{i} has {sorted(names)}")
print(f"{len(missing)} of {len(ids)} traces incomplete:", *missing[:10], sep="\n  ")
sys.exit(1 if missing else 0)
PY
}
TIMEOUT=90 retry "all $total checkouts placed during the scale-down are whole in Tempo" all_complete
k get pvc "queue-$removed" >/dev/null || fail "the removed sampler's queue claim was deleted"
pass "the queue claim of $removed is kept"
echo "autoscale check passed: $min -> $max -> $min samplers, $total traces, none lost"
