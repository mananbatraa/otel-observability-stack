#!/usr/bin/env bash
# Run scripts/smoke.sh against the kind cluster from scripts/kind-up.sh:
# port-forward every service to the port the compose stack uses, then run
# the same end-to-end checks (trace in Tempo, logs in Loki, metrics and SLO
# rules in Prometheus, dashboards in Grafana, LogQL alerts in Alertmanager).
# On Kubernetes this also proves the operator objects work: the collector's
# ServiceMonitor is scraped, the PrometheusRules load, the Grafana sidecar
# imports the dashboard ConfigMaps and the Loki sidecar the rule ConfigMaps.
set -euo pipefail
cd "$(dirname "$0")/.."

pids=()
cleanup() { kill "${pids[@]}" 2>/dev/null || true; }
trap cleanup EXIT

# forward <namespace> <service> <local:remote>: keep a port-forward up,
# restarting it if the pod behind it is replaced.
forward() {
  (while true; do kubectl -n "$1" port-forward "svc/$2" "$3" >/dev/null 2>&1; sleep 1; done) &
  pids+=($!)
}
forward shop otel-shop-storefront 8080:8080
forward shop otel-shop-orders 8081:8081
forward shop otel-shop-catalog 8082:8082
forward shop otel-shop-deadman 8083:8083
forward observability tempo 3200:3200
forward observability loki 3100:3100
forward observability kps-prometheus 9090:9090
forward observability kps-alertmanager 9093:9093
forward observability grafana 3000:80

# Rules that only make sense on Kubernetes: every PrometheusRule group the
# chart ships is loaded by the operator-managed Prometheus.
prom_groups() {
  curl -fsS localhost:9090/api/v1/rules | python3 -c '
import glob, json, re, sys
want = {m for f in glob.glob("deploy/prometheus/rules/*.yml") for m in re.findall(r"^  - name: (\S+)$", open(f).read(), re.M)}
have = {g["name"] for g in json.load(sys.stdin)["data"]["groups"]}
missing = want - have
print("missing:", sorted(missing)) if missing else None
sys.exit(1 if missing else 0)'
}
# Two endpoints (app + self metrics) per collector pod, gateways and
# samplers alike.
collector_scraped() {
  local want
  want=$(kubectl -n shop get pods -l 'app.kubernetes.io/name in (otel-collector,otel-collector-sampler)' --no-headers | wc -l)
  curl -fsS -G localhost:9090/api/v1/query --data-urlencode 'query=up{namespace="shop"} == 1' |
    python3 -c "import json,sys; sys.exit(0 if len(json.load(sys.stdin)['data']['result']) >= 2 * $want else 1)"
}
dashboards_in_folder() {
  curl -fsS 'http://admin:admin@localhost:3000/api/search?type=dash-db' | python3 -c '
import json, sys
d = json.load(sys.stdin)
ok = {x["uid"] for x in d if x.get("folderTitle") == "OTel Stack"} >= {"shop-overview", "shop-slo", "otel-pipeline"}
sys.exit(0 if ok else 1)'
}

deadline=$((SECONDS + ${TIMEOUT:-300}))
wait_for() {
  local what=$1; shift
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { echo "FAIL: $what" >&2; "$@" || true; exit 1; }
    sleep 3
  done
  echo "ok   $what"
}
wait_for "operator Prometheus loaded every PrometheusRule group from the chart" prom_groups
wait_for "ServiceMonitor targets (app + self metrics of every collector pod) are up" collector_scraped
wait_for "Grafana sidecar imported the dashboards into the 'OTel Stack' folder" dashboards_in_folder

GRAFANA=http://admin:admin@localhost:3000 TIMEOUT=${TIMEOUT:-300} ./scripts/smoke.sh

# deploy/kind/otel-shop.yaml runs the scale-out collector topology: prove
# the gateways route whole traces to each sampler over the headless Service.
if [[ "$(helm get values otel-shop -n shop -a -o json | python3 -c 'import json,sys; print(json.load(sys.stdin)["collector"]["scaleOut"]["enabled"])')" == True ]]; then
  read -r gateways samplers < <(helm get values otel-shop -n shop -a -o json |
    python3 -c 'import json,sys; s=json.load(sys.stdin)["collector"]["scaleOut"]; print(s["gateways"], s["samplers"])')
  GATEWAYS=$gateways SAMPLERS=$samplers TIMEOUT=${TIMEOUT:-300} ./scripts/scale-out-check.sh
fi

# deploy/kind/otel-shop.yaml autoscales the samplers: scale up and back
# down under load without losing a trace. Before the outage check, which
# replaces the Tempo pod behind our port-forward.
if kubectl -n shop get hpa otel-shop-collector-sampler >/dev/null 2>&1; then
  TIMEOUT=${TIMEOUT:-300} ./scripts/autoscale-check.sh
fi

# deploy/kind/otel-shop.yaml puts the export queues on PersistentVolumeClaims:
# take Tempo and Loki down, delete every collector pod, and require every
# checkout placed meanwhile to arrive once the backends are back.
if [[ "$(helm get values otel-shop -n shop -a -o json | python3 -c 'import json,sys; print(json.load(sys.stdin)["collector"]["queueStorage"]["persistence"]["enabled"])')" == True ]]; then
  PLATFORM=k8s TIMEOUT=${TIMEOUT:-300} ./scripts/outage-check.sh
fi
