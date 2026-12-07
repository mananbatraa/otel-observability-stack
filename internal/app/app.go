// Package app is the shared main() for the services: load config, set up
// telemetry, build the service, serve until SIGINT/SIGTERM, flush telemetry.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/config"
	"github.com/mananbatraa/otel-observability-stack/internal/faults"
	"github.com/mananbatraa/otel-observability-stack/internal/httpserver"
	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// Deps is what a service's builder receives.
type Deps struct {
	Config    config.Service
	Telemetry *telemetry.Telemetry
	Server    *httpserver.Server
	Faults    *faults.Injector
}

// Builder registers a service's routes on d.Server. It may return a
// background function that runs until the context is cancelled.
type Builder func(d Deps) (background func(context.Context), err error)

// Main runs a service and exits the process with a non-zero code on error.
func Main(name, defaultAddr string, build Builder) {
	if err := Run(context.Background(), name, defaultAddr, build); err != nil {
		slog.Error("service failed", "service", name, "error", err)
		os.Exit(1)
	}
}

// Run is Main without the exit, for tests.
func Run(ctx context.Context, name, defaultAddr string, build Builder) error {
	cfg, err := config.Load(nil, name, defaultAddr)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	tel, err := telemetry.Setup(ctx, cfg.Telemetry())
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tel.Shutdown(sctx); err != nil {
			slog.Warn("telemetry shutdown", "error", err)
		}
	}()

	inj, err := faults.New(faults.Settings{ErrorRate: cfg.ErrorRate, Latency: cfg.Latency})
	if err != nil {
		return fmt.Errorf("faults: %w", err)
	}
	srv := httpserver.New(cfg.Name, tel)
	bg, err := build(Deps{Config: cfg, Telemetry: tel, Server: srv, Faults: inj})
	if err != nil {
		return fmt.Errorf("build %s: %w", cfg.Name, err)
	}
	if bg != nil {
		go bg(ctx)
	}
	tel.Logger.Info("starting", "addr", cfg.Addr, "version", cfg.Version, "exporter", string(cfg.Exporter))
	return httpserver.Run(ctx, srv, cfg.Addr, cfg.ShutdownTimeout, drainDelay())
}

// drainDelay is how long to keep serving after readiness flips to false
// (SHUTDOWN_DRAIN_DELAY, default 0 locally; the Helm chart sets 5s).
func drainDelay() time.Duration {
	d, err := time.ParseDuration(config.String(nil, "SHUTDOWN_DRAIN_DELAY", "0s"))
	if err != nil || d < 0 {
		return 0
	}
	return d
}
