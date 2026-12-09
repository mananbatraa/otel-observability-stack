package configcheck

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The scale-out topology (deploy/otel-collector/gateway.yaml in front of
// config.yaml merged with sampler.yaml) is only correct if every span of a
// trace reaches the same sampler. These tests pin the pieces that make that
// true and that no single validator checks: the routing key, the merged
// sampler config, DNS discovery of every collector, and the chart values.

type pipeline struct {
	Receivers  []string `yaml:"receivers"`
	Processors []string `yaml:"processors"`
	Exporters  []string `yaml:"exporters"`
}

type collectorConfig struct {
	Receivers  map[string]any `yaml:"receivers"`
	Processors map[string]any `yaml:"processors"`
	Exporters  map[string]any `yaml:"exporters"`
	Service    struct {
		Pipelines map[string]pipeline `yaml:"pipelines"`
	} `yaml:"service"`
}

func readMap(t *testing.T, rel string) map[string]any {
	t.Helper()
	var m map[string]any
	readYAML(t, rel, &m)
	return m
}

// mergeConfig merges src over dst the way the collector merges several
// --config files: maps merge key by key, anything else (lists included)
// is replaced.
func mergeConfig(dst, src map[string]any) map[string]any {
	out := make(map[string]any, len(dst))
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := out[k].(map[string]any); ok {
				out[k] = mergeConfig(dm, sm)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func samplerConfig(t *testing.T) []byte {
	t.Helper()
	merged := mergeConfig(readMap(t, "deploy/otel-collector/config.yaml"), readMap(t, "deploy/otel-collector/sampler.yaml"))
	b, err := yaml.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMergeConfigReplacesListsAndMergesMaps(t *testing.T) {
	got := mergeConfig(
		map[string]any{"a": map[string]any{"x": 1, "l": []any{1, 2}}, "b": 1},
		map[string]any{"a": map[string]any{"l": []any{3}}, "c": 2},
	)
	a := got["a"].(map[string]any)
	if a["x"] != 1 || len(a["l"].([]any)) != 1 || got["b"] != 1 || got["c"] != 2 {
		t.Fatalf("merge = %v", got)
	}
}

func TestSamplerConfigIsWiredLikeTheSingleCollector(t *testing.T) {
	b := samplerConfig(t)
	checkCollectorWiring(t, b)

	var cfg collectorConfig
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	traces := cfg.Service.Pipelines["traces"]
	// The tail-sampling and connector wiring is inherited from config.yaml.
	for _, want := range []string{"spanmetrics", "servicegraph", "forward/sampling"} {
		if !slices.Contains(traces.Exporters, want) {
			t.Errorf("sampler traces pipeline lost exporter %s: %v", want, traces.Exporters)
		}
	}
	if !slices.Contains(cfg.Service.Pipelines["traces/sampled"].Processors, "tail_sampling") {
		t.Error("sampler does not tail-sample")
	}
	// Spans come in on a receiver of their own, so receiver="otlp" counts
	// each span once (at the gateway) in the pipeline dashboard.
	for name, p := range cfg.Service.Pipelines {
		if slices.Contains(p.Receivers, "otlp") {
			t.Errorf("sampler pipeline %s still receives on the edge receiver otlp", name)
		}
	}
	// Every sampler exports spanmetrics for every service: without a
	// per-collector label two Prometheus targets would write one series.
	if !slices.Contains(cfg.Service.Pipelines["metrics"].Processors, "resource/collector") {
		t.Error("sampler metrics are not tagged with collector.instance")
	}
}

func TestGatewayRoutesTracesByTraceID(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "deploy/otel-collector/gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	checkCollectorWiring(t, b)

	var cfg collectorConfig
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Service.Pipelines["traces"].Exporters; !slices.Equal(got, []string{"loadbalancing"}) {
		t.Errorf("gateway traces must go only to the loadbalancing exporter, got %v", got)
	}
	for name, p := range cfg.Service.Pipelines {
		for _, c := range append(append([]string{}, p.Processors...), p.Exporters...) {
			if c == "tail_sampling" || c == "spanmetrics" || c == "servicegraph" {
				t.Errorf("gateway pipeline %s runs %s, which needs whole traces (samplers only)", name, c)
			}
		}
	}
	var lb struct {
		RoutingKey string `yaml:"routing_key"`
		Resolver   struct {
			DNS struct {
				Hostname string `yaml:"hostname"`
				Port     string `yaml:"port"`
			} `yaml:"dns"`
		} `yaml:"resolver"`
	}
	raw, _ := yaml.Marshal(cfg.Exporters["loadbalancing"])
	if err := yaml.Unmarshal(raw, &lb); err != nil {
		t.Fatal(err)
	}
	if lb.RoutingKey != "traceID" {
		t.Errorf("routing_key = %q; anything but traceID splits traces across samplers", lb.RoutingKey)
	}
	if lb.Resolver.DNS.Hostname != "${env:SAMPLER_HOSTNAME}" {
		t.Errorf("DNS resolver hostname = %q, want ${env:SAMPLER_HOSTNAME}", lb.Resolver.DNS.Hostname)
	}
	// The samplers' gRPC receiver port.
	var sampler collectorConfig
	if err := yaml.Unmarshal(samplerConfig(t), &sampler); err != nil {
		t.Fatal(err)
	}
	raw, _ = yaml.Marshal(sampler.Receivers["otlp/loadbalanced"])
	if !strings.Contains(string(raw), ":"+lb.Resolver.DNS.Port+"\n") {
		t.Errorf("gateways send to port %s, sampler receiver is %s", lb.Resolver.DNS.Port, raw)
	}
	if !slices.Contains(cfg.Service.Pipelines["metrics"].Processors, "resource/collector") {
		t.Error("gateway metrics are not tagged with collector.instance")
	}
}

// Prometheus finds every collector through one DNS name, which the single
// collector and both scale-out tiers answer to.
func TestComposeCollectorsAreDiscoverable(t *testing.T) {
	var prom struct {
		ScrapeConfigs []struct {
			JobName      string `yaml:"job_name"`
			DNSSDConfigs []struct {
				Names []string `yaml:"names"`
			} `yaml:"dns_sd_configs"`
		} `yaml:"scrape_configs"`
	}
	readYAML(t, "deploy/prometheus/prometheus.yml", &prom)
	names := map[string]bool{}
	for _, sc := range prom.ScrapeConfigs {
		if strings.HasPrefix(sc.JobName, "otel-collector") {
			for _, d := range sc.DNSSDConfigs {
				for _, n := range d.Names {
					names[n] = true
				}
			}
		}
	}
	type composeFile struct {
		Services map[string]struct {
			Networks map[string]struct {
				Aliases []string `yaml:"aliases"`
			} `yaml:"networks"`
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	var base, scale composeFile
	readYAML(t, "docker-compose.yml", &base)
	readYAML(t, "docker-compose.scale-out.yml", &scale)
	check := func(file, svc string, c composeFile) {
		aliases := c.Services[svc].Networks["default"].Aliases
		found := false
		for _, a := range aliases {
			found = found || names[a]
		}
		if !found {
			t.Errorf("%s: %s has no alias Prometheus discovers (%v not in %v)", file, svc, aliases, names)
		}
	}
	check("docker-compose.yml", "otel-collector", base)
	check("docker-compose.scale-out.yml", "otel-collector-sampler", scale)
	if got := scale.Services["otel-collector"].Environment["SAMPLER_HOSTNAME"]; got != "otel-collector-sampler" {
		t.Errorf("gateways resolve samplers at %q, want the otel-collector-sampler service", got)
	}
}

// The kind job runs the scale-out topology with several samplers, so CI
// exercises trace-ID routing over a headless Service.
func TestKindRunsScaleOut(t *testing.T) {
	var v struct {
		Collector struct {
			ScaleOut struct {
				Enabled  bool `yaml:"enabled"`
				Gateways int  `yaml:"gateways"`
				Samplers int  `yaml:"samplers"`
			} `yaml:"scaleOut"`
		} `yaml:"collector"`
	}
	readYAML(t, "deploy/kind/otel-shop.yaml", &v)
	so := v.Collector.ScaleOut
	if !so.Enabled || so.Gateways < 2 || so.Samplers < 2 {
		t.Errorf("kind values must run >=2 gateways and >=2 samplers, got %+v", so)
	}
	b, err := os.ReadFile(filepath.Join(root, "scripts/kind-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`scale-out-check\.sh`).Match(b) {
		t.Error("kind-smoke.sh does not run scripts/scale-out-check.sh")
	}
}
