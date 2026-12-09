#!/usr/bin/env bash
# Checks for the scale-out collector topology (gateways routing traces by
# trace ID to tail samplers), run after scripts/smoke.sh against a stack
# under load: docker-compose.scale-out.yml or the kind cluster.
#
#   PROM=http://localhost:9090 GATEWAYS=2 SAMPLERS=2 ./scripts/scale-out-check.sh
#
# The decisive check is the service graph: the servicegraph connector on a
# sampler pairs each client span with its server span. If spans of one
# trace were spread over samplers (round-robin, or routing by service),
# most edges would expire unpaired (measured: 93% with routing_key=service,
# 13% with traceID, the same as a single collector).
set -euo pipefail

PROM=${PROM:-http://localhost:9090}
GATEWAYS=${GATEWAYS:-2}
SAMPLERS=${SAMPLERS:-2}
TIMEOUT=${TIMEOUT:-180}
MAX_UNPAIRED=${MAX_UNPAIRED:-0.5}

fail() { echo "FAIL: $*" >&2; exit 1; }
retry() {
  local what=$1; shift
  local deadline=$((SECONDS + TIMEOUT))
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { "$@" || true; fail "$what (timed out after ${TIMEOUT}s)"; }
    sleep 3
  done
  echo "ok   $what"
}

# value <promql>: the single scalar result, or "none".
value() {
  curl -fsS -G "$PROM/api/v1/query" --data-urlencode "query=$1" | python3 -c '
import json, sys
r = json.load(sys.stdin)["data"]["result"]
print(r[0]["value"][1] if r else "none")'
}
# at_least <promql> <n>
at_least() {
  local v; v=$(value "$1")
  echo "$1 = $v (want >= $2)"
  [[ "$v" != none ]] && python3 -c "import sys; sys.exit(0 if float('$v') >= $2 else 1)"
}
at_most() {
  local v; v=$(value "$1")
  echo "$1 = $v (want <= $2)"
  [[ "$v" != none ]] && python3 -c "import sys; sys.exit(0 if float('$v') <= $2 else 1)"
}

retry "all $GATEWAYS gateways resolved all $SAMPLERS samplers" at_least \
  "count(otelcol_loadbalancer_num_backends >= $SAMPLERS)" "$GATEWAYS"
retry "every sampler receives load-balanced spans" at_least \
  'count(sum by (instance) (rate(otelcol_receiver_accepted_spans_total{receiver="otlp/loadbalanced"}[1m])) > 0)' "$SAMPLERS"
retry "every sampler exports span metrics (tagged collector_instance)" at_least \
  'count(count by (collector_instance) (traces_span_metrics_calls_total))' "$SAMPLERS"
retry "gateways deliver to samplers without errors" at_most \
  'sum(rate(otelcol_loadbalancer_backend_outcome_total{success="false"}[2m])) or vector(0)' 0
retry "service-graph edges pair up (one trace -> one sampler)" at_most \
  'sum(rate(otelcol_connector_servicegraph_expired_edges_total[2m])) / sum(rate(otelcol_connector_servicegraph_total_edges_total[2m]))' "$MAX_UNPAIRED"
echo "scale-out check passed"
