package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mananbatraa/otel-observability-stack/internal/telemetry"
)

func env(m map[string]string) Env {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestLoadDefaults(t *testing.T) {
	s, err := Load(env(nil), "orders", ":8081")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "orders" || s.Addr != ":8081" || s.Exporter != telemetry.ExporterOTLP ||
		s.SampleRatio != 1 || s.MetricInterval != 10*time.Second || s.LogLevel != slog.LevelInfo {
		t.Fatalf("defaults = %+v", s)
	}
	tc := s.Telemetry()
	if tc.ServiceName != "orders" || tc.Namespace != "shop" {
		t.Fatalf("telemetry config = %+v", tc)
	}
}

func TestLoadOverrides(t *testing.T) {
	s, err := Load(env(map[string]string{
		"OTEL_SERVICE_NAME": "orders-canary", "ADDR": ":9000", "TELEMETRY_EXPORTER": "none",
		"TRACE_SAMPLE_RATIO": "0.25", "METRIC_EXPORT_INTERVAL": "2s", "LOG_LEVEL": "debug",
		"FAULT_ERROR_RATE": "0.5", "FAULT_LATENCY": "150ms", "SERVICE_VERSION": " 1.2.3 ",
	}), "orders", ":8081")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "orders-canary" || s.Addr != ":9000" || s.Exporter != telemetry.ExporterNone ||
		s.SampleRatio != 0.25 || s.MetricInterval != 2*time.Second || s.LogLevel != slog.LevelDebug ||
		s.ErrorRate != 0.5 || s.Latency != 150*time.Millisecond || s.Version != "1.2.3" {
		t.Fatalf("overrides = %+v", s)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := map[string]map[string]string{
		"TRACE_SAMPLE_RATIO":     {"TRACE_SAMPLE_RATIO": "abc"},
		"sample range":           {"TRACE_SAMPLE_RATIO": "1.5"},
		"METRIC_EXPORT_INTERVAL": {"METRIC_EXPORT_INTERVAL": "soon"},
		"negative":               {"FAULT_LATENCY": "-1s"},
		"LOG_LEVEL":              {"LOG_LEVEL": "loud"},
		"TELEMETRY_EXPORTER":     {"TELEMETRY_EXPORTER": "jaeger"},
		"FAULT_ERROR_RATE":       {"FAULT_ERROR_RATE": "2"},
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(m), "x", ":1")
			if err == nil {
				t.Fatal("want error")
			}
			for k := range m {
				if !strings.Contains(err.Error(), k) {
					t.Errorf("error %q does not name %s", err, k)
				}
			}
		})
	}
}

func TestString(t *testing.T) {
	e := env(map[string]string{"A": "x", "B": "  "})
	if String(e, "A", "d") != "x" || String(e, "B", "d") != "d" || String(e, "C", "d") != "d" {
		t.Fatal("String lookup wrong")
	}
}

func TestDuration(t *testing.T) {
	e := env(map[string]string{"SET": " 90s ", "BLANK": " ", "BAD": "soon", "NEGATIVE": "-1s"})
	for key, want := range map[string]time.Duration{"SET": 90 * time.Second, "BLANK": time.Minute, "MISSING": time.Minute} {
		if got, err := Duration(e, key, time.Minute); err != nil || got != want {
			t.Errorf("Duration(%s) = %v, %v; want %v", key, got, err, want)
		}
	}
	for _, key := range []string{"BAD", "NEGATIVE"} {
		if _, err := Duration(e, key, time.Minute); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("Duration(%s) error = %v, want one naming the variable", key, err)
		}
	}
}
