// Command loadgen sends a browse/checkout traffic mix to the storefront.
// It is instrumented too, so every trace starts at the simulated client.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/config"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/loadgen"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := loadgen.Config{}
	flag.StringVar(&cfg.TargetURL, "target", config.String(nil, "TARGET_URL", "http://localhost:8080"), "storefront base URL (TARGET_URL)")
	flag.Float64Var(&cfg.RPS, "rps", envFloat("RPS", 10), "arrival rate per second (RPS)")
	flag.DurationVar(&cfg.Duration, "duration", envDuration("DURATION", 0), "run time, 0 = until interrupted (DURATION)")
	flag.Float64Var(&cfg.CheckoutRatio, "checkout-ratio", envFloat("CHECKOUT_RATIO", 0.3), "fraction of requests that check out (CHECKOUT_RATIO)")
	flag.IntVar(&cfg.Customers, "customers", 500, "customer pool size")
	flag.IntVar(&cfg.MaxInFlight, "max-in-flight", 200, "maximum concurrent requests")
	report := flag.Duration("report", 30*time.Second, "progress report interval")
	flag.Parse()

	svc, err := config.Load(nil, "loadgen", ":0")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tel, err := telemetry.Setup(ctx, svc.Telemetry())
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tel.Shutdown(sctx)
	}()

	gen, err := loadgen.New(cfg, httpserver.NewClient(tel, 15*time.Second))
	if err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(*report)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s := gen.Stats.Summary()
				slog.Info("progress", "requests", s.Total, "errors", s.Errors, "dropped", s.Dropped)
			}
		}
	}()
	slog.Info("starting load", "target", cfg.TargetURL, "rps", cfg.RPS, "duration", cfg.Duration.String())
	fmt.Print(gen.Run(ctx).String())
	return nil
}

func envFloat(key string, def float64) float64 {
	var f float64
	if _, err := fmt.Sscan(config.String(nil, key, fmt.Sprint(def)), &f); err != nil {
		return def
	}
	return f
}

func envDuration(key string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(config.String(nil, key, def.String()))
	if err != nil {
		return def
	}
	return d
}
