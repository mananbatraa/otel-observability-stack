// Command orders places orders: reserve stock, charge payment, compensate.
package main

import (
	"context"
	"strconv"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/app"
	"github.com/mananbatraa/otel-observability-stack/internal/config"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/orders"
	"github.com/mananbatraa/otel-observability-stack/internal/shop"
)

func main() {
	app.Main("orders", ":8081", func(d app.Deps) (func(context.Context), error) {
		decline, err := strconv.ParseFloat(config.String(nil, "PAYMENT_DECLINE_RATE", "0.03"), 64)
		if err != nil || decline < 0 || decline > 1 {
			decline = 0.03
		}
		catalog := &shop.Client{
			Service: "catalog",
			BaseURL: config.String(nil, "CATALOG_URL", "http://localhost:8082"),
			HTTP:    httpserver.NewClient(d.Telemetry, 5*time.Second),
		}
		gw := orders.SimulatedGateway{DeclineRate: decline, MinLatency: 15 * time.Millisecond, MaxLatency: 60 * time.Millisecond}
		svc, err := orders.New(orders.NewRepo(), catalog, gw, d.Faults, d.Telemetry)
		if err != nil {
			return nil, err
		}
		svc.Register(d.Server)
		return nil, nil
	})
}
