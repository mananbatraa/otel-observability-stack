// Command deadman notifies someone when the alerting pipeline itself stops:
// it expects a steady Watchdog heartbeat from Prometheus via Alertmanager.
package main

import (
	"context"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/app"
	"github.com/mananbatraa/otel-observability-stack/internal/config"
	"github.com/mananbatraa/otel-observability-stack/internal/deadman"
)

func main() {
	app.Main("deadman", ":8083", func(d app.Deps) (func(context.Context), error) {
		timeout, err := config.Duration(nil, "DEADMAN_TIMEOUT", 3*time.Minute)
		if err != nil {
			return nil, err
		}
		repeat, err := config.Duration(nil, "DEADMAN_REPEAT_INTERVAL", time.Hour)
		if err != nil {
			return nil, err
		}
		sw, err := deadman.New(deadman.Settings{
			Timeout:        timeout,
			NotifyURL:      config.String(nil, "DEADMAN_NOTIFY_URL", ""),
			RepeatInterval: repeat,
		}, d.Telemetry.Logger)
		if err != nil {
			return nil, err
		}
		sw.Register(d.Server)
		return sw.Run, nil
	})
}
