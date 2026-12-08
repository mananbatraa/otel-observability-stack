# syntax=docker/dockerfile:1
# One image per service: docker build --build-arg SERVICE=orders .
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG SERVICE=storefront
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${SERVICE}

FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
ENV SERVICE_VERSION=${VERSION}
COPY --from=build /out/app /app
# Numeric UID (distroless "nonroot"): Kubernetes can only enforce
# runAsNonRoot for an image whose USER is numeric.
USER 65532:65532
ENTRYPOINT ["/app"]
