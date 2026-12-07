// Package telemetry wires up OpenTelemetry traces, metrics and logs for a
// service: one resource, OTLP/gRPC exporters for all three signals, W3C
// trace-context + baggage propagation, Go runtime metrics, and an slog logger
// that writes JSON to stdout and ships the same records over OTLP with the
// active trace and span IDs attached.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	otellog "go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// Exporter selects where telemetry goes.
type Exporter string

const (
	// ExporterOTLP sends all signals to an OTLP/gRPC endpoint, configured by
	// the standard OTEL_EXPORTER_OTLP_* environment variables.
	ExporterOTLP Exporter = "otlp"
	// ExporterNone keeps the SDK running (so context propagation and span
	// IDs in logs still work) but exports nothing. Used by tests and local
	// runs without a collector.
	ExporterNone Exporter = "none"
)

// Config describes the service that is being instrumented.
type Config struct {
	ServiceName    string
	ServiceVersion string
	Namespace      string
	Environment    string
	Exporter       Exporter
	// SampleRatio is the parent-based trace ID ratio for root spans (0..1].
	SampleRatio float64
	// MetricInterval is how often metrics are pushed.
	MetricInterval time.Duration
	// LogLevel is the minimum level written to stdout and OTLP.
	LogLevel slog.Level
	// Stdout is where JSON logs are written; defaults to os.Stdout.
	Stdout io.Writer
}

// Telemetry holds the configured providers. Use Shutdown to flush them.
type Telemetry struct {
	Tracer         trace.Tracer
	Meter          metric.Meter
	Logger         *slog.Logger
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
	LoggerProvider otellog.LoggerProvider
	Propagator     propagation.TextMapPropagator

	shutdowns []func(context.Context) error
}

// Shutdown flushes and stops every provider, returning all errors joined.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	var errs []error
	// Reverse order: logs and metrics may still reference spans.
	for i := len(t.shutdowns) - 1; i >= 0; i-- {
		if err := t.shutdowns[i](ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Resource builds the OTel resource describing this service. Attributes in
// OTEL_RESOURCE_ATTRIBUTES are merged on top so operators can add e.g.
// k8s.pod.name via the downward API.
func Resource(ctx context.Context, cfg Config) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(cfg.ServiceName),
		semconv.ServiceVersion(cfg.ServiceVersion),
	}
	if cfg.Namespace != "" {
		attrs = append(attrs, semconv.ServiceNamespace(cfg.Namespace))
	}
	if cfg.Environment != "" {
		attrs = append(attrs, semconv.DeploymentEnvironmentName(cfg.Environment))
	}
	if host, err := os.Hostname(); err == nil {
		attrs = append(attrs, semconv.ServiceInstanceID(host))
	}
	return resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attrs...),
		resource.WithFromEnv(),
	)
}

// Setup installs global providers for cfg and returns them. On error every
// provider created so far is shut down.
func Setup(ctx context.Context, cfg Config) (*Telemetry, error) {
	if cfg.ServiceName == "" {
		return nil, errors.New("telemetry: ServiceName is required")
	}
	if cfg.SampleRatio <= 0 || cfg.SampleRatio > 1 {
		cfg.SampleRatio = 1
	}
	if cfg.MetricInterval <= 0 {
		cfg.MetricInterval = 10 * time.Second
	}
	if cfg.Stdout == nil {
		cfg.Stdout = os.Stdout
	}

	res, err := Resource(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}

	t := &Telemetry{
		Propagator: propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{}, propagation.Baggage{},
		),
	}
	fail := func(err error) (*Telemetry, error) {
		_ = t.Shutdown(context.Background())
		return nil, err
	}

	// Traces.
	tpOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
	}
	if cfg.Exporter == ExporterOTLP {
		exp, err := otlptracegrpc.New(ctx)
		if err != nil {
			return fail(fmt.Errorf("telemetry: trace exporter: %w", err))
		}
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)
	t.shutdowns = append(t.shutdowns, tp.Shutdown)
	t.TracerProvider = tp

	// Metrics.
	mpOpts := []sdkmetric.Option{sdkmetric.WithResource(res), sdkmetric.WithView(Views()...)}
	if cfg.Exporter == ExporterOTLP {
		exp, err := otlpmetricgrpc.New(ctx)
		if err != nil {
			return fail(fmt.Errorf("telemetry: metric exporter: %w", err))
		}
		mpOpts = append(mpOpts, sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(cfg.MetricInterval)),
		))
	}
	mp := sdkmetric.NewMeterProvider(mpOpts...)
	t.shutdowns = append(t.shutdowns, mp.Shutdown)
	t.MeterProvider = mp

	// Logs.
	var lp otellog.LoggerProvider = lognoop.NewLoggerProvider()
	if cfg.Exporter == ExporterOTLP {
		exp, err := otlploggrpc.New(ctx)
		if err != nil {
			return fail(fmt.Errorf("telemetry: log exporter: %w", err))
		}
		sdkLP := sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
		)
		t.shutdowns = append(t.shutdowns, sdkLP.Shutdown)
		lp = sdkLP
	}
	t.LoggerProvider = lp

	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetTextMapPropagator(t.Propagator)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Default().Warn("opentelemetry error", "error", err)
	}))

	if err := runtime.Start(runtime.WithMeterProvider(mp)); err != nil {
		return fail(fmt.Errorf("telemetry: runtime metrics: %w", err))
	}

	scope := "github.com/mananbatraa/otel-observability-stack/" + cfg.ServiceName
	t.Tracer = tp.Tracer(scope)
	t.Meter = mp.Meter(scope)
	t.Logger = NewLogger(cfg.Stdout, cfg.LogLevel,
		otelslog.NewHandler(scope, otelslog.WithLoggerProvider(lp)),
	).With("service", cfg.ServiceName)
	slog.SetDefault(t.Logger)
	return t, nil
}

// FromProviders assembles a Telemetry from existing SDK providers without
// touching the global providers. Tests use it with in-memory exporters.
func FromProviders(name string, tp *sdktrace.TracerProvider, mp *sdkmetric.MeterProvider,
	lp *sdklog.LoggerProvider, stdout io.Writer, level slog.Level,
) *Telemetry {
	scope := "github.com/mananbatraa/otel-observability-stack/" + name
	return &Telemetry{
		Tracer:         tp.Tracer(scope),
		Meter:          mp.Meter(scope),
		Logger:         NewLogger(stdout, level, otelslog.NewHandler(scope, otelslog.WithLoggerProvider(lp))).With("service", name),
		TracerProvider: tp,
		MeterProvider:  mp,
		LoggerProvider: lp,
		Propagator: propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{}, propagation.Baggage{},
		),
		shutdowns: []func(context.Context) error{tp.Shutdown, mp.Shutdown, lp.Shutdown},
	}
}

// Noop returns a Telemetry with no-op OpenTelemetry providers: no spans,
// metrics or OTLP logs are produced, but JSON logs are still written to
// stdout. It is the "uninstrumented" baseline for overhead benchmarks.
func Noop(name string, stdout io.Writer, level slog.Level) *Telemetry {
	scope := "github.com/mananbatraa/otel-observability-stack/" + name
	tp := tracenoop.NewTracerProvider()
	mp := metricnoop.NewMeterProvider()
	lp := lognoop.NewLoggerProvider()
	return &Telemetry{
		Tracer:         tp.Tracer(scope),
		Meter:          mp.Meter(scope),
		Logger:         NewLogger(stdout, level).With("service", name),
		TracerProvider: tp,
		MeterProvider:  mp,
		LoggerProvider: lp,
		Propagator: propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{}, propagation.Baggage{},
		),
	}
}
