// Package logqlcheck validates the Loki side of the observability config
// without running Loki: every LogQL expression in the ruler rules and the
// Grafana dashboards must parse with Loki's own parser, stream selectors
// may only use labels Loki indexes for OTLP logs, alerts follow the same
// severity/runbook conventions as the Prometheus ones, and the log message
// the panic alert matches is the one the services actually log.
//
// It is a separate module from tools/configcheck because Loki pins an
// older Prometheus than the one configcheck uses for promtool parity.
package logqlcheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"gopkg.in/yaml.v3"
)

const root = "../.."

// indexLabels are the stream labels Loki 3 creates from OTLP resource
// attributes by default (everything else is structured metadata). A stream
// selector on any other label matches nothing.
var indexLabels = map[string]bool{
	"service_name":                true,
	"service_namespace":           true,
	"service_instance_id":         true,
	"deployment_environment_name": true,
	"deployment_environment":      true,
}

type rule struct {
	Record      string            `yaml:"record"`
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

type ruleFile struct {
	Groups []struct {
		Name     string `yaml:"name"`
		Interval string `yaml:"interval"`
		Rules    []rule `yaml:"rules"`
	} `yaml:"groups"`
}

func loadRules(t *testing.T) map[string]ruleFile {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(root, "deploy/loki/rules/*.yml"))
	if len(files) == 0 {
		t.Fatal("no Loki rule files in deploy/loki/rules")
	}
	out := map[string]ruleFile{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var rf ruleFile
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		dec.KnownFields(true)
		if err := dec.Decode(&rf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out[filepath.Base(f)] = rf
	}
	return out
}

func checkSelectors(t *testing.T, where string, e syntax.Expr) {
	t.Helper()
	var n int
	e.Walk(func(e syntax.Expr) bool {
		if m, ok := e.(*syntax.MatchersExpr); ok {
			n++
			for _, lm := range m.Matchers() {
				if !indexLabels[lm.Name] {
					t.Errorf("%s: stream selector uses %q, which is not an index label (use a | label filter on structured metadata)", where, lm.Name)
				}
			}
		}
		return true
	})
	if n == 0 {
		t.Errorf("%s: no stream selector", where)
	}
}

var metricNameRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

func TestLokiRules(t *testing.T) {
	seen := map[string]bool{}
	for file, rf := range loadRules(t) {
		if len(rf.Groups) == 0 {
			t.Errorf("%s: no groups", file)
		}
		for _, g := range rf.Groups {
			for _, r := range g.Rules {
				where := file + ":" + r.Record + r.Alert
				if (r.Record == "") == (r.Alert == "") {
					t.Errorf("%s: exactly one of record/alert must be set", where)
					continue
				}
				name := r.Record + r.Alert
				if seen[name] {
					t.Errorf("%s: duplicate rule name", where)
				}
				seen[name] = true
				// Ruler rules must be metric (sample) queries.
				e, err := syntax.ParseSampleExpr(r.Expr)
				if err != nil {
					t.Errorf("%s: %v\n  expr: %s", where, err, r.Expr)
					continue
				}
				checkSelectors(t, where, e)
				if r.Record != "" {
					if !metricNameRe.MatchString(r.Record) || !strings.Contains(r.Record, ":") {
						t.Errorf("%s: recording rule name should be level:metric:operation", where)
					}
					continue
				}
				if sev := r.Labels["severity"]; sev != "page" && sev != "ticket" {
					t.Errorf("%s: severity %q, want page or ticket", where, sev)
				}
				if r.Labels["source"] != "loki" {
					t.Errorf("%s: label source=loki missing (Alertmanager/Grafana tell rulers apart by it)", where)
				}
				if r.Annotations["summary"] == "" || r.Annotations["description"] == "" {
					t.Errorf("%s: summary and description annotations are required", where)
				}
				checkRunbookAnchor(t, where, r.Annotations["runbook_url"])
			}
		}
	}
	for _, want := range []string{"shop:log_records:rate1m", "ShopErrorLogBurst", "ShopHandlerPanic"} {
		if !seen[want] {
			t.Errorf("rule %s missing", want)
		}
	}
}

var panicMsgRe = regexp.MustCompile(`PanicLogMessage\s*=\s*"([^"]+)"`)

// TestPanicAlertMatchesLoggedMessage ties the LogQL line filter to the Go
// constant the HTTP server logs, so renaming one breaks the build, not the
// alert.
func TestPanicAlertMatchesLoggedMessage(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(root, "internal/httpserver/httpserver.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := panicMsgRe.FindSubmatch(src)
	if m == nil {
		t.Fatal("PanicLogMessage constant not found in internal/httpserver/httpserver.go")
	}
	msg := string(m[1])
	for _, rf := range loadRules(t) {
		for _, g := range rf.Groups {
			for _, r := range g.Rules {
				if r.Alert != "ShopHandlerPanic" {
					continue
				}
				e, err := syntax.ParseExpr(r.Expr)
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range syntax.ExtractLineFilters(e) {
					if f.Op == "" && f.Match == msg && f.Ty.String() == "|=" {
						return
					}
				}
				t.Fatalf("ShopHandlerPanic does not filter on |= %q: %s", msg, r.Expr)
			}
		}
	}
	t.Fatal("ShopHandlerPanic not found")
}

// TestDashboardLogQL parses every Loki query in the provisioned dashboards
// (Grafana variables substituted) and checks Prometheus queries of
// log-derived series refer to a Loki recording rule that exists.
func TestDashboardLogQL(t *testing.T) {
	recorded := map[string]bool{}
	for _, rf := range loadRules(t) {
		for _, g := range rf.Groups {
			for _, r := range g.Rules {
				if r.Record != "" {
					recorded[r.Record] = true
				}
			}
		}
	}
	vars := strings.NewReplacer("$service", "storefront", "$level", "error|warn", "$__auto", "1m", "$__interval", "1m")
	recordRe := regexp.MustCompile(`shop:log_[a-z_]+:[a-z0-9_]+`)

	files, _ := filepath.Glob(filepath.Join(root, "deploy/grafana/dashboards/*.json"))
	var lokiQueries int
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Panels []struct {
				Title   string `json:"title"`
				Targets []struct {
					Expr       string `json:"expr"`
					Datasource *struct {
						UID string `json:"uid"`
					} `json:"datasource"`
				} `json:"targets"`
			} `json:"panels"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, p := range d.Panels {
			for _, tg := range p.Targets {
				where := filepath.Base(f) + ": " + p.Title
				if tg.Datasource != nil && tg.Datasource.UID == "loki" {
					lokiQueries++
					e, err := syntax.ParseExpr(vars.Replace(tg.Expr))
					if err != nil {
						t.Errorf("%s: %v\n  expr: %s", where, err, tg.Expr)
						continue
					}
					checkSelectors(t, where, e)
					continue
				}
				for _, name := range recordRe.FindAllString(tg.Expr, -1) {
					if !recorded[name] {
						t.Errorf("%s: queries %s, which no Loki recording rule produces", where, name)
					}
				}
			}
		}
	}
	if lokiQueries == 0 {
		t.Error("no Loki queries found in dashboards")
	}
}

var anchorRe = regexp.MustCompile(`(?m)^#+\s+(.+)$`)

func checkRunbookAnchor(t *testing.T, where, url string) {
	t.Helper()
	if !strings.HasPrefix(url, "docs/runbooks.md#") {
		t.Errorf("%s: runbook_url %q must point into docs/runbooks.md", where, url)
		return
	}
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
