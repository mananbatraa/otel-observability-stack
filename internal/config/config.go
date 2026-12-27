// Package config reads service settings from environment variables.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// Service holds the settings shared by every service binary.
type Service struct {
	Name            string
	Version         string
	Addr            string
	Environment     string
	Exporter        telemetry.Exporter
	SampleRatio     float64
	MetricInterval  time.Duration
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
	// ErrorRate and Latency are the initial fault-injection settings.
	ErrorRate float64
	Latency   time.Duration
}

// Env is a lookup function, os.LookupEnv in production and a map in tests.
type Env func(string) (string, bool)

// Load reads the common service settings. name is the default service name
// and defaultAddr the default listen address.
func Load(env Env, name, defaultAddr string) (Service, error) {
	if env == nil {
		env = os.LookupEnv
	}
	r := reader{env: env}
	s := Service{
		Name:            r.str("OTEL_SERVICE_NAME", name),
		Version:         r.str("SERVICE_VERSION", "dev"),
		Addr:            r.str("ADDR", defaultAddr),
		Environment:     r.str("DEPLOYMENT_ENVIRONMENT", "local"),
		Exporter:        telemetry.Exporter(r.str("TELEMETRY_EXPORTER", string(telemetry.ExporterOTLP))),
		SampleRatio:     r.float("TRACE_SAMPLE_RATIO", 1),
		MetricInterval:  r.duration("METRIC_EXPORT_INTERVAL", 10*time.Second),
		LogLevel:        r.level("LOG_LEVEL", slog.LevelInfo),
		ShutdownTimeout: r.duration("SHUTDOWN_TIMEOUT", 10*time.Second),
		ErrorRate:       r.float("FAULT_ERROR_RATE", 0),
		Latency:         r.duration("FAULT_LATENCY", 0),
	}
	if r.err != nil {
		return Service{}, r.err
	}
	switch s.Exporter {
	case telemetry.ExporterOTLP, telemetry.ExporterNone:
	default:
		return Service{}, fmt.Errorf("TELEMETRY_EXPORTER: unknown exporter %q (want otlp or none)", s.Exporter)
	}
	if s.SampleRatio <= 0 || s.SampleRatio > 1 {
		return Service{}, fmt.Errorf("TRACE_SAMPLE_RATIO: %v not in (0, 1]", s.SampleRatio)
	}
	if s.ErrorRate < 0 || s.ErrorRate > 1 {
		return Service{}, fmt.Errorf("FAULT_ERROR_RATE: %v not in [0, 1]", s.ErrorRate)
	}
	return s, nil
}

// Telemetry converts the settings into a telemetry.Config.
func (s Service) Telemetry() telemetry.Config {
	return telemetry.Config{
		ServiceName:    s.Name,
		ServiceVersion: s.Version,
		Namespace:      "shop",
		Environment:    s.Environment,
		Exporter:       s.Exporter,
		SampleRatio:    s.SampleRatio,
		MetricInterval: s.MetricInterval,
		LogLevel:       s.LogLevel,
	}
}

// String reads a string setting with a default, for service-specific keys.
func String(env Env, key, def string) string {
	if env == nil {
		env = os.LookupEnv
	}
	return reader{env: env}.str(key, def)
}

// Duration reads a non-negative duration setting with a default, for
// service-specific keys.
func Duration(env Env, key string, def time.Duration) (time.Duration, error) {
	if env == nil {
		env = os.LookupEnv
	}
	r := reader{env: env}
	d := r.duration(key, def)
	return d, r.err
}

type reader struct {
	env Env
	err error
}

func (r reader) str(key, def string) string {
	if v, ok := r.env(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func (r *reader) float(key string, def float64) float64 {
	v, ok := r.env(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil && r.err == nil {
		r.err = fmt.Errorf("%s: %w", key, err)
	}
	return f
}

func (r *reader) duration(key string, def time.Duration) time.Duration {
	v, ok := r.env(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil && r.err == nil {
		r.err = fmt.Errorf("%s: %w", key, err)
	}
	if d < 0 && r.err == nil {
		r.err = fmt.Errorf("%s: must not be negative", key)
	}
	return d
}

func (r *reader) level(key string, def slog.Level) slog.Level {
	v, ok := r.env(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.TrimSpace(v))); err != nil && r.err == nil {
		r.err = fmt.Errorf("%s: %w", key, err)
	}
	return l
}
