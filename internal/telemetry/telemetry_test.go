package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
)

func TestSetupRequiresServiceName(t *testing.T) {
	if _, err := Setup(context.Background(), Config{}); err == nil {
		t.Fatal("want error for empty service name")
	}
}

func TestSetupNoneExporterInstallsGlobals(t *testing.T) {
	var out bytes.Buffer
	tel, err := Setup(context.Background(), Config{ServiceName: "svc", ServiceVersion: "1.0", Exporter: ExporterNone, Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tel.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if otel.GetTracerProvider() != tel.TracerProvider {
		t.Fatal("global tracer provider not installed")
	}
	fields := otel.GetTextMapPropagator().Fields()
	if !strings.Contains(strings.Join(fields, ","), "traceparent") || !strings.Contains(strings.Join(fields, ","), "baggage") {
		t.Fatalf("propagator fields = %v", fields)
	}

	ctx, span := tel.Tracer.Start(context.Background(), "op")
	tel.Logger.InfoContext(ctx, "hello", "k", "v")
	span.End()
	var rec map[string]any
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil {
		t.Fatalf("stdout not JSON: %q", out.String())
	}
	if rec["trace_id"] != span.SpanContext().TraceID().String() || rec["service"] != "svc" || rec["k"] != "v" {
		t.Fatalf("log record = %v", rec)
	}
}

func TestResourceIncludesServiceAndEnvAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k8s.pod.name=pod-1")
	res, err := Resource(context.Background(), Config{ServiceName: "orders", ServiceVersion: "2", Namespace: "shop", Environment: "test"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, kv := range res.Attributes() {
		got[string(kv.Key)] = kv.Value.String()
	}
	for k, v := range map[string]string{
		"service.name": "orders", "service.version": "2", "service.namespace": "shop",
		"deployment.environment.name": "test", "k8s.pod.name": "pod-1", "telemetry.sdk.language": "go",
	} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestLoggerLevelsAndFanout(t *testing.T) {
	var a, b bytes.Buffer
	extra := slog.NewJSONHandler(&b, &slog.HandlerOptions{Level: slog.LevelDebug})
	log := NewLogger(&a, slog.LevelWarn, extra).With("svc", "x").WithGroup("g")
	log.Info("dropped")
	log.Warn("kept", "n", 1)
	if strings.Contains(a.String(), "dropped") || strings.Contains(b.String(), "dropped") {
		t.Fatal("info record passed a warn-level logger")
	}
	for _, buf := range []*bytes.Buffer{&a, &b} {
		if !strings.Contains(buf.String(), `"kept"`) || !strings.Contains(buf.String(), `"g":{"n":1}`) || !strings.Contains(buf.String(), `"svc":"x"`) {
			t.Fatalf("missing record/attrs: %s", buf.String())
		}
	}
	if strings.Contains(a.String(), "trace_id") {
		t.Fatal("trace_id added without a span")
	}
}

func TestViewsCoverSLOThreshold(t *testing.T) {
	found := false
	for i, b := range LatencyBuckets {
		if i > 0 && b <= LatencyBuckets[i-1] {
			t.Fatalf("buckets not increasing at %d", i)
		}
		found = found || b == SLOLatencyThreshold
	}
	if !found {
		t.Fatalf("SLO threshold %v is not a bucket boundary", SLOLatencyThreshold)
	}
	if len(Views()) == 0 {
		t.Fatal("no views")
	}
}

func TestNoopRecordsNothingButStillLogs(t *testing.T) {
	var out bytes.Buffer
	tel := Noop("svc", &out, slog.LevelInfo)
	ctx, span := tel.Tracer.Start(context.Background(), "op")
	if span.SpanContext().IsValid() || span.IsRecording() {
		t.Error("noop tracer should not record spans")
	}
	span.End()
	tel.Logger.InfoContext(ctx, "hello")
	if !strings.Contains(out.String(), `"msg":"hello"`) || !strings.Contains(out.String(), `"service":"svc"`) {
		t.Errorf("stdout = %q", out.String())
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

func TestForceSampled(t *testing.T) {
	m, _ := baggage.NewMember(ForceSampleKey, "true")
	b, _ := baggage.New(m)
	if !ForceSampled(baggage.ContextWithBaggage(context.Background(), b)) {
		t.Error("baggage debug.force_sample=true not detected")
	}
	if ForceSampled(context.Background()) {
		t.Error("empty context reported as force-sampled")
	}
}
