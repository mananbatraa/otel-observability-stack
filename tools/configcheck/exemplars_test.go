package configcheck

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/rulefmt"
	"github.com/prometheus/prometheus/promql/parser"
	"gopkg.in/yaml.v3"
)

// Exemplars are trace IDs attached to histogram buckets; Grafana draws them
// as dots that open the trace in Tempo. With tail sampling, an exemplar
// recorded before the sampling decision (by the SDK, or by the spanmetrics
// connector that sees 100% of spans) usually names a trace Tempo never
// stored: measured on the compose stack, 19 of 72 (26%) opened a trace.
// These tests pin the fix: exemplars come only from the spanmetrics
// connector that runs after tail sampling.

const (
	exemplarConnector = "spanmetrics/exemplars"
	// Prometheus names of that connector's series (namespace traces.kept).
	exemplarMetricPrefix = "traces_kept_"
)

type spanmetricsConfig struct {
	Namespace string `yaml:"namespace"`
	Histogram struct {
		Unit string `yaml:"unit"`
	} `yaml:"histogram"`
	Exemplars struct {
		Enabled bool `yaml:"enabled"`
	} `yaml:"exemplars"`
}

type exemplarCollector struct {
	Connectors map[string]spanmetricsConfig `yaml:"connectors"`
	Service    struct {
		Pipelines map[string]pipeline `yaml:"pipelines"`
	} `yaml:"service"`
}

// checkExemplarWiring checks one collector config (single collector or the
// merged sampler).
func checkExemplarWiring(t *testing.T, where string, b []byte) {
	t.Helper()
	var cfg exemplarCollector
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	ex, ok := cfg.Connectors[exemplarConnector]
	if !ok {
		t.Fatalf("%s: no %s connector", where, exemplarConnector)
	}
	if !ex.Exemplars.Enabled {
		t.Errorf("%s: %s does not emit exemplars", where, exemplarConnector)
	}
	// Its counts cover kept traces only (mostly errors and slow requests):
	// a namespace of its own keeps them apart from the RED series.
	if ex.Namespace == "" || ex.Namespace == "traces.span.metrics" ||
		strings.ReplaceAll(ex.Namespace, ".", "_")+"_" != exemplarMetricPrefix {
		t.Errorf("%s: %s namespace %q, want one that yields %s* series", where, exemplarConnector, ex.Namespace, exemplarMetricPrefix)
	}
	// Exemplar values are drawn on the same axis as the SDK's
	// http_server_request_duration_seconds.
	if ex.Histogram.Unit != "s" {
		t.Errorf("%s: %s histogram unit %q, want s (the panels are in seconds)", where, exemplarConnector, ex.Histogram.Unit)
	}

	for name, c := range cfg.Connectors {
		if strings.HasPrefix(name, "spanmetrics") && name != exemplarConnector && c.Exemplars.Enabled {
			t.Errorf("%s: %s sees spans before tail sampling, so its exemplars name dropped traces; disable them", where, name)
		}
	}
	feeds := 0
	for name, p := range cfg.Service.Pipelines {
		if !slices.Contains(p.Exporters, exemplarConnector) {
			continue
		}
		feeds++
		if !slices.Contains(p.Processors, "tail_sampling") || !slices.Contains(p.Exporters, "otlp/tempo") {
			t.Errorf("%s: pipeline %s feeds %s but is not the tail-sampled pipeline that exports to Tempo", where, name, exemplarConnector)
		}
	}
	if feeds != 1 {
		t.Errorf("%s: %s is fed by %d pipelines, want exactly the sampled one", where, exemplarConnector, feeds)
	}
	if !slices.Contains(cfg.Service.Pipelines["metrics"].Receivers, exemplarConnector) {
		t.Errorf("%s: metrics pipeline does not receive %s", where, exemplarConnector)
	}
}

func TestExemplarsComeFromKeptTraces(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "deploy/otel-collector/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	checkExemplarWiring(t, "config.yaml", b)
	checkExemplarWiring(t, "config.yaml+sampler.yaml", samplerConfig(t))
}

// TestServicesRecordNoExemplars: the SDK records exemplars for every sampled
// span (head sampling keeps all), before the collector's tail decision.
// Both deployments switch that off.
func TestServicesRecordNoExemplars(t *testing.T) {
	var compose struct {
		Anchors map[string]any `yaml:"x-service"`
	}
	readYAML(t, "docker-compose.yml", &compose)
	env, _ := compose.Anchors["environment"].(map[string]any)
	if got := env["OTEL_METRICS_EXEMPLAR_FILTER"]; got != "always_off" {
		t.Errorf("docker-compose.yml x-service environment: OTEL_METRICS_EXEMPLAR_FILTER = %v, want always_off", got)
	}

	// The chart's shared container env (rendered output is checked by CI's
	// kubeconform; here the template text is enough).
	b, err := os.ReadFile(filepath.Join(root, "charts/otel-shop/templates/_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := string(b)
	start := strings.Index(tpl, `define "otel-shop.commonEnv"`)
	if start < 0 {
		t.Fatal("no otel-shop.commonEnv template")
	}
	block, _, found := strings.Cut(tpl[start:], "{{- end -}}")
	if !found {
		t.Fatal("otel-shop.commonEnv has no end")
	}
	if !strings.Contains(block, "- name: OTEL_METRICS_EXEMPLAR_FILTER\n  value: always_off") {
		t.Error("chart commonEnv does not set OTEL_METRICS_EXEMPLAR_FILTER=always_off")
	}
}

// TestDashboardExemplarsNameStoredTraces: every panel query that asks for
// exemplars reads them from the kept-traces histogram, and those queries
// are drawn only as exemplars (the series itself is a biased latency).
func TestDashboardExemplarsNameStoredTraces(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root, "deploy/grafana/dashboards/*.json"))
	exemplarQueries := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		for _, p := range d.Panels {
			where := filepath.Base(f) + ": " + p.Title
			hidden := map[string]bool{}
			for _, o := range p.FieldConfig.Overrides {
				if o.Matcher.ID != "byName" {
					continue
				}
				for _, pr := range o.Properties {
					var h struct{ Viz, Legend, Tooltip bool }
					if pr.ID == "custom.hideFrom" && json.Unmarshal(pr.Value, &h) == nil && h.Viz && h.Legend && h.Tooltip {
						hidden[o.Matcher.Options] = true
					}
				}
			}
			for _, tg := range p.Targets {
				if tg.Datasource == nil || tg.Datasource.UID != "prometheus" {
					continue
				}
				e := parseExpr(t, where, dashboardVars.Replace(tg.Expr))
				if e == nil {
					continue
				}
				kept := false
				for _, n := range metricNames(e) {
					kept = kept || strings.HasPrefix(n, exemplarMetricPrefix)
				}
				if tg.Exemplar {
					exemplarQueries++
					if !kept {
						t.Errorf("%s: query %s asks for exemplars from metrics recorded before tail sampling: %s", where, tg.RefID, tg.Expr)
					}
				}
				if kept && (!tg.Exemplar || !hidden[tg.Legend]) {
					t.Errorf("%s: query %s reads %s* (kept traces only, biased); use it only as a hidden exemplar source", where, tg.RefID, exemplarMetricPrefix)
				}
			}
		}
	}
	if exemplarQueries == 0 {
		t.Error("no dashboard query shows exemplars")
	}
}

// TestRulesIgnoreKeptTraceMetrics: kept-trace series are an exemplar
// source, not a measurement; an SLO or alert on them would see the error
// and slow traces tail sampling favours, not the real traffic.
func TestRulesIgnoreKeptTraceMetrics(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root, "deploy/prometheus/rules/*.yml"))
	if len(files) == 0 {
		t.Fatal("no rule files")
	}
	for _, f := range files {
		groups, errs := rulefmt.ParseFile(f, false, model.UTF8Validation, parser.NewParser(parser.Options{}), slog.New(slog.DiscardHandler))
		if len(errs) > 0 {
			t.Fatalf("%s: %v", f, errs)
		}
		for _, g := range groups.Groups {
			for _, r := range g.Rules {
				e, err := parser.NewParser(parser.Options{}).ParseExpr(r.Expr)
				if err != nil {
					continue // reported by TestAlertRulesParseAndUseKnownMetrics
				}
				for _, n := range metricNames(e) {
					if strings.HasPrefix(n, exemplarMetricPrefix) {
						t.Errorf("%s: %s%s queries %s", filepath.Base(f), r.Record, r.Alert, n)
					}
				}
			}
		}
	}
}
