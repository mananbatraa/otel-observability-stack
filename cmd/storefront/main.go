// Command storefront is the public API gateway in front of catalog and orders.
package main

import (
	"context"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/app"
	"github.com/mananbatraa/otel-observability-stack/internal/config"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/shop"
	"github.com/mananbatraa/otel-observability-stack/internal/storefront"
)

func main() {
	app.Main("storefront", ":8080", func(d app.Deps) (func(context.Context), error) {
		client := httpserver.NewClient(d.Telemetry, 10*time.Second)
		svc, err := storefront.New(
			&shop.Client{Service: "catalog", BaseURL: config.String(nil, "CATALOG_URL", "http://localhost:8082"), HTTP: client},
			&shop.Client{Service: "orders", BaseURL: config.String(nil, "ORDERS_URL", "http://localhost:8081"), HTTP: client},
			d.Faults, d.Telemetry,
		)
		if err != nil {
			return nil, err
		}
		svc.Register(d.Server)
		return nil, nil
	})
}
