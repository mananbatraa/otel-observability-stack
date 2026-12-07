#!/usr/bin/env bash
# Build the service images from locally compiled binaries, for environments
# where `docker build` cannot download Go modules. CI builds the real
# Dockerfile instead.
set -euo pipefail
cd "$(dirname "$0")/.."

ctx="$(mktemp -d)"
trap 'rm -r -- "$ctx"' EXIT

cat >"$ctx/Dockerfile" <<'DOCKERFILE'
FROM gcr.io/distroless/static-debian12:nonroot
COPY app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
DOCKERFILE

for svc in storefront orders catalog loadgen; do
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$ctx/app" "./cmd/$svc"
  docker build -q -t "otel-stack/$svc:dev" "$ctx" >/dev/null
  echo "built otel-stack/$svc:dev"
done
