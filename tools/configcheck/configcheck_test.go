// Package configcheck validates the observability configuration in deploy/
// without running any backend: every PromQL expression in the alert rules
// and dashboards must parse, dashboards may only reference provisioned
// datasources, panel layout must be sane, and every metric the rules and
// dashboards query must be one the stack actually produces.
package configcheck

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/rulefmt"
	"github.com/prometheus/prometheus/promql/parser"
	"gopkg.in/yaml.v3"
)

const root = "../.."

// knownMetrics are metric-name prefixes produced by the stack: the
// services' OTel instruments (after the collector's Prometheus naming),
// the collector's connectors and own telemetry, Prometheus itself, and the
// recording rules. A dashboard or rule that queries anything else is
// referring to a metric that will never exist (usually a typo or a rename).
var knownMetrics = []string{
	"http_server_request_duration_seconds",
	"http_client_request_duration_seconds",
	"shop_orders_total",
	"shop_order_value",
	"shop_checkout_duration_seconds",
	"shop_payment_duration_seconds",
	"shop_catalog_stock",
	"shop_catalog_reservations_total",
	"go_memory_used_bytes",
	"go_memory_allocated_bytes_total",
	"go_goroutine_count",
	"target_info",
	"traces_service_graph_request",
	"traces_span_metrics_",
	"traces_kept_", // spanmetrics/exemplars: kept traces only, exemplar source
	"otelcol_",
	"prometheus_",
	"up",
	"slo:",
	"shop:log_records:", // Loki ruler recording rules (deploy/loki/rules), remote-written
}

func known(name string) bool {
	for _, k := range knownMetrics {
		if name == k || strings.HasPrefix(name, k) {
			return true
		}
	}
	return false
}

// dashboardVars replaces Grafana variables so the query parses as PromQL.
var dashboardVars = strings.NewReplacer(
	"$__rate_interval", "1m",
	"$__interval", "1m",
	"$service", "storefront",
	"$slo", "storefront-availability",
)

func parseExpr(t *testing.T, where, expr string) parser.Expr {
	t.Helper()
	e, err := parser.NewParser(parser.Options{}).ParseExpr(expr)
	if err != nil {
		t.Errorf("%s: %v\n  expr: %s", where, err, expr)
		return nil
	}
	return e
}

func metricNames(e parser.Expr) []string {
	var names []string
	parser.Inspect(e, func(n parser.Node, _ []parser.Node) error {
		if vs, ok := n.(*parser.VectorSelector); ok {
			name := vs.Name
			if name == "" {
				for _, m := range vs.LabelMatchers {
					if m.Name == "__name__" {
						name = m.Value
					}
				}
			}
			if name != "" {
				names = append(names, name)
			}
		}
		return nil
	})
	return names
}

func checkKnown(t *testing.T, where string, e parser.Expr) {
	t.Helper()
	for _, n := range metricNames(e) {
		if !known(n) {
			t.Errorf("%s: queries unknown metric %q", where, n)
		}
	}
	checkTargetInfo(t, where, e)
}

// checkTargetInfo rejects selectors that filter target_info by a resource
// attribute label. resource_to_telemetry_conversion copies resource
// attributes onto every metric except target_info: there the Prometheus
// exporter turns service.namespace/service.name into job and
// service.instance.id into instance, so target_info{service_name="x"}
// matches nothing. (ShopServiceTelemetryMissing and the overview's Service
// variable both did this; promtool tests with hand-written series passed.)
func checkTargetInfo(t *testing.T, where string, e parser.Expr) {
	t.Helper()
	parser.Inspect(e, func(n parser.Node, _ []parser.Node) error {
		vs, ok := n.(*parser.VectorSelector)
		if !ok || vs.Name != "target_info" {
			return nil
		}
		for _, m := range vs.LabelMatchers {
			if strings.HasPrefix(m.Name, "service_") {
				t.Errorf("%s: target_info has no %s label (the exporter maps it to job); select on a metric that carries resource labels", where, m.Name)
			}
		}
		return nil
	})
}

func TestAlertRulesParseAndUseKnownMetrics(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root, "deploy/prometheus/rules/*.yml"))
	if len(files) < 2 {
		t.Fatalf("expected rule files, found %v", files)
	}
	recorded := map[string]bool{}
	for _, f := range files {
		groups, errs := rulefmt.ParseFile(f, false, model.UTF8Validation, parser.NewParser(parser.Options{}), slog.New(slog.DiscardHandler))
		if len(errs) > 0 {
			t.Fatalf("%s: %v", f, errs)
		}
		for _, g := range groups.Groups {
			for _, r := range g.Rules {
				where := filepath.Base(f) + ":" + r.Record + r.Alert
				e := parseExpr(t, where, r.Expr)
				if e != nil {
					checkKnown(t, where, e)
				}
				if r.Record != "" {
					recorded[r.Record] = true
					continue
				}
				sev := r.Labels["severity"]
				// Watchdog always fires and must never look actionable.
				if r.Alert == "Watchdog" {
					if sev != "none" {
						t.Errorf("%s: severity %q, want none", where, sev)
					}
				} else if sev != "page" && sev != "ticket" {
					t.Errorf("%s: severity %q, want page or ticket", where, sev)
				}
				if !strings.HasPrefix(r.Annotations["runbook_url"], "docs/runbooks.md#") {
					t.Errorf("%s: missing runbook_url", where)
				}
				checkRunbookAnchor(t, where, r.Annotations["runbook_url"])
			}
		}
	}
	for _, want := range []string{"slo:sli_error:ratio_rate5m", "slo:sli_error:ratio_rate3d", "slo:error_budget:ratio"} {
		if !recorded[want] {
			t.Errorf("recording rule %s missing", want)
		}
	}
}

var anchorRe = regexp.MustCompile(`(?m)^#+\s+(.+)$`)

func checkRunbookAnchor(t *testing.T, where, url string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "docs/runbooks.md"))
	if err != nil {
		t.Fatalf("read runbooks: %v", err)
	}
	anchor := strings.TrimPrefix(url, "docs/runbooks.md#")
	for _, m := range anchorRe.FindAllStringSubmatch(string(b), -1) {
		slug := strings.ToLower(strings.TrimSpace(m[1]))
		slug = regexp.MustCompile(`[^a-z0-9 -]`).ReplaceAllString(slug, "")
		slug = strings.ReplaceAll(slug, " ", "-")
		if slug == anchor {
			return
		}
	}
	t.Errorf("%s: runbook anchor #%s has no heading in docs/runbooks.md", where, anchor)
}

type dashboard struct {
	UID        string  `json:"uid"`
	Title      string  `json:"title"`
	Panels     []panel `json:"panels"`
	Templating struct {
		List []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Definition string `json:"definition"`
		} `json:"list"`
	} `json:"templating"`
}

var labelValuesRe = regexp.MustCompile(`^label_values\((.+),\s*[a-zA-Z_][a-zA-Z0-9_]*\)$`)

type panel struct {
	ID         int    `json:"id"`
	Type       string `json:"type"`
	Title      string `json:"title"`
	Datasource *struct {
		UID string `json:"uid"`
	} `json:"datasource"`
	GridPos     struct{ X, Y, W, H int } `json:"gridPos"`
	FieldConfig struct {
		Overrides []struct {
			Matcher struct {
				ID      string `json:"id"`
				Options string `json:"options"`
			} `json:"matcher"`
			Properties []struct {
				ID    string          `json:"id"`
				Value json.RawMessage `json:"value"`
			} `json:"properties"`
		} `json:"overrides"`
	} `json:"fieldConfig"`
	Targets []struct {
		Expr       string `json:"expr"`
		RefID      string `json:"refId"`
		Legend     string `json:"legendFormat"`
		Exemplar   bool   `json:"exemplar"`
		Datasource *struct {
			UID string `json:"uid"`
		} `json:"datasource"`
	} `json:"targets"`
}

func provisionedUIDs(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "deploy/grafana/provisioning/datasources/datasources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Datasources []struct {
			UID      string         `yaml:"uid"`
			JSONData map[string]any `yaml:"jsonData"`
		} `yaml:"datasources"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	uids := map[string]bool{}
	for _, d := range cfg.Datasources {
		uids[d.UID] = true
	}
	return uids
}

func TestDatasourceCrossLinksResolve(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "deploy/grafana/provisioning/datasources/datasources.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	uids := provisionedUIDs(t)
	// Every datasourceUid referenced inside jsonData (exemplars, trace to
	// logs, derived fields, service map) must be a provisioned datasource.
	refs := regexp.MustCompile(`datasourceUid:\s*(\S+)`).FindAllStringSubmatch(string(b), -1)
	if len(refs) < 5 {
		t.Fatalf("expected cross-links, found %d", len(refs))
	}
	for _, m := range refs {
		if !uids[m[1]] {
			t.Errorf("datasourceUid %q is not provisioned", m[1])
		}
	}
}

func TestDashboards(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root, "deploy/grafana/dashboards/*.json"))
	if len(files) < 3 {
		t.Fatalf("expected dashboards, found %v", files)
	}
	uids := provisionedUIDs(t)
	seenUID := map[string]string{}
	for _, f := range files {
		name := filepath.Base(f)
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d.UID == "" || d.Title == "" {
			t.Errorf("%s: uid and title are required", name)
		}
		if other, dup := seenUID[d.UID]; dup {
			t.Errorf("%s: uid %q also used by %s", name, d.UID, other)
		}
		seenUID[d.UID] = name

		for _, v := range d.Templating.List {
			if v.Type != "query" {
				continue
			}
			m := labelValuesRe.FindStringSubmatch(v.Definition)
			if m == nil {
				t.Errorf("%s: variable %s: expected label_values(<selector>, <label>), got %q", name, v.Name, v.Definition)
				continue
			}
			if e := parseExpr(t, name+": variable "+v.Name, m[1]); e != nil {
				checkKnown(t, name+": variable "+v.Name, e)
			}
		}

		ids := map[int]bool{}
		queries := 0
		for _, p := range d.Panels {
			where := name + ": " + p.Title
			if ids[p.ID] {
				t.Errorf("%s: duplicate panel id %d", where, p.ID)
			}
			ids[p.ID] = true
			if p.GridPos.X < 0 || p.GridPos.W <= 0 || p.GridPos.X+p.GridPos.W > 24 {
				t.Errorf("%s: gridPos %+v outside the 24-column grid", where, p.GridPos)
			}
			if p.Datasource != nil && p.Datasource.UID != "" && !uids[p.Datasource.UID] {
				t.Errorf("%s: datasource %q is not provisioned", where, p.Datasource.UID)
			}
			for _, tg := range p.Targets {
				if tg.Datasource == nil || tg.Datasource.UID != "prometheus" {
					continue
				}
				queries++
				// Operator endpoints must not count as user traffic.
				if strings.Contains(tg.Expr, "http_server_request_duration") && !strings.Contains(tg.Expr, `http_route!~"/admin/.*"`) {
					t.Errorf("%s: server RED query does not exclude /admin routes: %s", where, tg.Expr)
				}
				e := parseExpr(t, where, dashboardVars.Replace(tg.Expr))
				if e != nil {
					checkKnown(t, where, e)
				}
			}
		}
		if queries == 0 {
			t.Errorf("%s: no Prometheus queries", name)
		}
	}
	keys := make([]string, 0, len(seenUID))
	for k := range seenUID {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("validated dashboards: %v", keys)
}

func TestCollectorConfigWiring(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "deploy/otel-collector/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	checkCollectorWiring(t, b)
}

// checkCollectorWiring checks one collector config (a file, or the merge of
// several): signal pipelines exist, processor order, every component a
// pipeline names is defined, and connectors are wired both ways.
func checkCollectorWiring(t *testing.T, b []byte) {
	t.Helper()
	var cfg struct {
		Receivers  map[string]any `yaml:"receivers"`
		Processors map[string]any `yaml:"processors"`
		Exporters  map[string]any `yaml:"exporters"`
		Connectors map[string]any `yaml:"connectors"`
		Service    struct {
			Pipelines map[string]struct {
				Receivers  []string `yaml:"receivers"`
				Processors []string `yaml:"processors"`
				Exporters  []string `yaml:"exporters"`
			} `yaml:"pipelines"`
		} `yaml:"service"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []string{"traces", "metrics", "logs"} {
		if _, ok := cfg.Service.Pipelines[sig]; !ok {
			t.Fatalf("no %s pipeline", sig)
		}
	}
	for sig, p := range cfg.Service.Pipelines {
		if len(p.Processors) == 0 || p.Processors[0] != "memory_limiter" {
			t.Errorf("%s: memory_limiter must be the first processor, got %v", sig, p.Processors)
		}
		if p.Processors[len(p.Processors)-1] != "batch" {
			t.Errorf("%s: batch should be the last processor, got %v", sig, p.Processors)
		}
		for _, r := range p.Receivers {
			if _, ok := cfg.Receivers[r]; !ok {
				if _, ok := cfg.Connectors[r]; !ok {
					t.Errorf("%s: receiver %q is not defined", sig, r)
				}
			}
		}
		for _, e := range p.Exporters {
			if _, ok := cfg.Exporters[e]; !ok {
				if _, ok := cfg.Connectors[e]; !ok {
					t.Errorf("%s: exporter %q is not defined", sig, e)
				}
			}
		}
		for _, pr := range p.Processors {
			if _, ok := cfg.Processors[pr]; !ok {
				t.Errorf("%s: processor %q is not defined", sig, pr)
			}
		}
	}
	// Connectors must be used as an exporter in one pipeline and a receiver
	// in another, or they silently do nothing.
	for c := range cfg.Connectors {
		var in, out bool
		for _, p := range cfg.Service.Pipelines {
			for _, r := range p.Receivers {
				in = in || r == c
			}
			for _, e := range p.Exporters {
				out = out || e == c
			}
		}
		if !in || !out {
			t.Errorf("connector %q is not wired both ways (receiver=%v exporter=%v)", c, in, out)
		}
	}
}

// TestTailSamplingKeepsMetricsComplete guards the trace pipeline order:
// spanmetrics and servicegraph must see every span (they feed the SLO
// rules), so no pipeline may both tail-sample and feed those connectors,
// and Tempo must only receive spans that went through tail sampling.
func TestTailSamplingKeepsMetricsComplete(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "deploy/otel-collector/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Processors map[string]struct {
			Policies []struct {
				Name string `yaml:"name"`
				Type string `yaml:"type"`
			} `yaml:"policies"`
		} `yaml:"processors"`
		Service struct {
			Pipelines map[string]struct {
				Receivers  []string `yaml:"receivers"`
				Processors []string `yaml:"processors"`
				Exporters  []string `yaml:"exporters"`
			} `yaml:"pipelines"`
		} `yaml:"service"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	has := func(xs []string, prefix string) bool {
		for _, x := range xs {
			if x == prefix || strings.HasPrefix(x, prefix+"/") {
				return true
			}
		}
		return false
	}
	sampledToTempo := false
	for name, p := range cfg.Service.Pipelines {
		sampled := has(p.Processors, "tail_sampling")
		// spanmetrics/exemplars (own namespace, exemplar source only) is the
		// one connector allowed after sampling; TestExemplarsOnlyNameStoredTraces
		// pins that its series stay out of rules.
		red := slices.DeleteFunc(slices.Clone(p.Exporters), func(e string) bool { return e == exemplarConnector })
		if sampled && (has(red, "spanmetrics") || has(red, "servicegraph")) {
			t.Errorf("pipeline %s tail-samples before spanmetrics/servicegraph: RED metrics would undercount", name)
		}
		if has(p.Exporters, "otlp/tempo") {
			if !sampled {
				t.Errorf("pipeline %s exports to Tempo without tail sampling", name)
			}
			sampledToTempo = true
		}
	}
	if !sampledToTempo {
		t.Fatal("no pipeline exports sampled traces to Tempo")
	}
	ts, ok := cfg.Processors["tail_sampling"]
	if !ok {
		t.Fatal("tail_sampling processor not configured")
	}
	types := map[string]bool{}
	for _, pol := range ts.Policies {
		types[pol.Type] = true
	}
	// Errors and SLO-violating latency must always be kept, whatever the
	// baseline percentage, or exemplars and alerts link to missing traces.
	for _, want := range []string{"status_code", "latency", "boolean_attribute", "probabilistic"} {
		if !types[want] {
			t.Errorf("tail_sampling has no %s policy", want)
		}
	}
}

// TestSLOThresholdIsABucket guards the coupling between the services'
// histogram buckets (internal/telemetry/views.go) and the latency SLO rule:
// the le="0.3" bucket must exist or the SLI silently reads as 100% bad.
func TestSLOThresholdIsABucket(t *testing.T) {
	rules, err := os.ReadFile(filepath.Join(root, "deploy/prometheus/rules/slo.rules.yml"))
	if err != nil {
		t.Fatal(err)
	}
	views, err := os.ReadFile(filepath.Join(root, "internal/telemetry/views.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`le="([0-9.]+)"`).FindAllStringSubmatch(string(rules), -1)
	if len(m) == 0 {
		t.Fatal("no le= matcher in the SLO rules")
	}
	bm := regexp.MustCompile(`(?s)LatencyBuckets = \[\]float64\{(.*?)\}`).FindStringSubmatch(string(views))
	if bm == nil {
		t.Fatal("LatencyBuckets not found in views.go")
	}
	buckets := map[string]bool{}
	for _, b := range strings.Split(bm[1], ",") {
		buckets[strings.TrimSpace(b)] = true
	}
	for _, le := range m {
		if !buckets[le[1]] {
			t.Errorf("SLO rule uses le=%q but the services have no such bucket (%s)", le[1], strings.TrimSpace(bm[1]))
		}
	}
}
