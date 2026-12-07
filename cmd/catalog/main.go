// Command catalog serves the product catalog and stock reservations.
package main

import (
	"context"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/app"
	"github.com/mananbatraa/otel-observability-stack/internal/catalog"
	"github.com/mananbatraa/otel-observability-stack/internal/config"
)

func main() {
	app.Main("catalog", ":8082", func(d app.Deps) (func(context.Context), error) {
		svc, err := catalog.New(catalog.NewStore(catalog.DefaultProducts()), d.Faults, d.Telemetry)
		if err != nil {
			return nil, err
		}
		svc.Register(d.Server)
		interval, err := time.ParseDuration(config.String(nil, "RESTOCK_INTERVAL", "30s"))
		if err != nil || interval <= 0 {
			interval = 30 * time.Second
		}
		return func(ctx context.Context) { svc.RestockLoop(ctx, interval) }, nil
	})
}
