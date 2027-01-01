#!/usr/bin/env bash
# Install the whole stack on a local kind cluster: kube-prometheus-stack,
# Tempo and Loki from their upstream charts, then the otel-shop chart with
# locally built images. CI runs this and then scripts/kind-smoke.sh.
#
#   ./scripts/kind-up.sh            # creates the cluster if needed
#   KIND_CLUSTER=dev ./scripts/kind-up.sh
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=${KIND_CLUSTER:-otel-shop}
TAG=${IMAGE_TAG:-kind}
PREFIX=ghcr.io/mananbatraa/otel-observability-stack
# Upstream charts, pinned (OCI, so no `helm repo add`).
KPS_CHART=oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack
KPS_VERSION=${KPS_VERSION:-82.16.0}
TEMPO_CHART=oci://ghcr.io/grafana/helm-charts/tempo
TEMPO_VERSION=${TEMPO_VERSION:-1.24.4}
LOKI_CHART=oci://ghcr.io/grafana/helm-charts/loki
LOKI_VERSION=${LOKI_VERSION:-6.55.0}
# CPU metrics for the sampler autoscaler (kind does not ship it).
METRICS_SERVER_VERSION=${METRICS_SERVER_VERSION:-v0.9.2}

step() { echo; echo "=== $*"; }

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  step "creating kind cluster $CLUSTER"
  kind create cluster --name "$CLUSTER" --wait 120s
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null

if [[ "${SKIP_BUILD:-}" != 1 ]]; then
  for svc in storefront orders catalog loadgen deadman; do
    step "building $svc"
    docker build -q --build-arg SERVICE="$svc" -t "$PREFIX/$svc:$TAG" .
  done
fi
step "loading images into kind"
kind load docker-image --name "$CLUSTER" \
  "$PREFIX/storefront:$TAG" "$PREFIX/orders:$TAG" "$PREFIX/catalog:$TAG" "$PREFIX/loadgen:$TAG" "$PREFIX/deadman:$TAG"

kubectl create namespace observability --dry-run=client -o yaml | kubectl apply -f -

step "metrics-server $METRICS_SERVER_VERSION"
kubectl apply -f "https://github.com/kubernetes-sigs/metrics-server/releases/download/$METRICS_SERVER_VERSION/components.yaml"
# kind's kubelets serve self-signed certificates.
kubectl -n kube-system patch deployment metrics-server --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'

step "kube-prometheus-stack $KPS_VERSION"
helm upgrade --install kps "$KPS_CHART" --version "$KPS_VERSION" -n observability \
  -f deploy/kind/kube-prometheus-stack.yaml --wait --timeout 10m

step "tempo $TEMPO_VERSION"
helm upgrade --install tempo "$TEMPO_CHART" --version "$TEMPO_VERSION" -n observability \
  -f deploy/kind/tempo.yaml --wait --timeout 5m

step "loki $LOKI_VERSION"
helm upgrade --install loki "$LOKI_CHART" --version "$LOKI_VERSION" -n observability \
  -f deploy/kind/loki.yaml --wait --timeout 10m

step "otel-shop"
helm upgrade --install otel-shop charts/otel-shop -n shop --create-namespace \
  -f deploy/kind/otel-shop.yaml --set image.tag="$TAG" --wait --timeout 5m

kubectl get pods -A
