// Package telemetrytest builds a telemetry.Telemetry backed by in-memory
// exporters so tests can assert on spans, metrics and log records.
package telemetrytest

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"

	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

// Harness is an in-memory telemetry pipeline for one service.
type Harness struct {
	*telemetry.Telemetry
	Spans   *tracetest.SpanRecorder
	Metrics *sdkmetric.ManualReader
	Logs    *LogExporter
	Stdout  *SyncBuffer
}

// New returns a harness for service name, shut down when t ends. Spans
// may be shared between harnesses by passing the same recorder, so a
// multi-service test sees one combined trace.
func New(t testing.TB, name string, spans *tracetest.SpanRecorder) *Harness {
	t.Helper()
	if spans == nil {
		spans = tracetest.NewSpanRecorder()
	}
	res := resource.NewSchemaless(semconv.ServiceName(name))
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithSpanProcessor(spans))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(reader),
		sdkmetric.WithView(telemetry.Views()...))
	logs := &LogExporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewSimpleProcessor(logs)))
	stdout := &SyncBuffer{}
	h := &Harness{
		Telemetry: telemetry.FromProviders(name, tp, mp, lp, stdout, slog.LevelDebug),
		Spans:     spans,
		Metrics:   reader,
		Logs:      logs,
		Stdout:    stdout,
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h
}

// Collect reads the current metrics.
func (h *Harness) Collect(t testing.TB) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := h.Metrics.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	return rm
}

// Find returns the metric with the given name, or false.
func Find(rm metricdata.ResourceMetrics, name string) (metricdata.Metrics, bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	return metricdata.Metrics{}, false
}

// LogExporter keeps exported log records in memory.
type LogExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
	discard bool
}

// Export implements sdklog.Exporter.
func (e *LogExporter) Export(_ context.Context, rs []sdklog.Record) error {
	if e.discard {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rs {
		e.records = append(e.records, r.Clone())
	}
	return nil
}

// Shutdown implements sdklog.Exporter.
func (e *LogExporter) Shutdown(context.Context) error { return nil }

// ForceFlush implements sdklog.Exporter.
func (e *LogExporter) ForceFlush(context.Context) error { return nil }

// Records returns a copy of the exported records.
func (e *LogExporter) Records() []sdklog.Record {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sdklog.Record(nil), e.records...)
}

// SyncBuffer is a goroutine-safe bytes.Buffer.
type SyncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *SyncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// String returns the buffer contents.
func (s *SyncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// NewDiscarding returns a Telemetry with the production SDK pipeline shape
// (batch span processor, periodic metric reader, batch log processor) whose
// exporters drop everything. It measures what instrumentation costs a
// request without measuring a network exporter.
func NewDiscarding(tb testing.TB, name string, stdout io.Writer) *telemetry.Telemetry {
	tb.Helper()
	res := resource.NewSchemaless(semconv.ServiceName(name))
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res),
		sdktrace.WithBatcher(tracetest.NewNoopExporter()))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithView(telemetry.Views()...),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(discardMetrics{}, sdkmetric.WithInterval(10*time.Second))))
	lp := sdklog.NewLoggerProvider(sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(&LogExporter{discard: true})))
	tel := telemetry.FromProviders(name, tp, mp, lp, stdout, slog.LevelInfo)
	tb.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return tel
}

// discardMetrics is a metric exporter that drops every batch.
type discardMetrics struct{}

func (discardMetrics) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (discardMetrics) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}
func (discardMetrics) Export(context.Context, *metricdata.ResourceMetrics) error { return nil }
func (discardMetrics) ForceFlush(context.Context) error                          { return nil }
func (discardMetrics) Shutdown(context.Context) error                            { return nil }
