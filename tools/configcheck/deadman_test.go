package configcheck

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The dead man's switch works only if four files agree: the Watchdog rule,
// the Alertmanager route that relays it, the deadman service that receives
// it and the address it is deployed at. A mismatch pages falsely forever,
// or, worse, is "fixed" by switching the page off.

type amRoute struct {
	Receiver       string    `yaml:"receiver"`
	Matchers       []string  `yaml:"matchers"`
	GroupInterval  string    `yaml:"group_interval"`
	RepeatInterval string    `yaml:"repeat_interval"`
	Routes         []amRoute `yaml:"routes"`
}

type amConfig struct {
	Route     amRoute `yaml:"route"`
	Receivers []struct {
		Name           string `yaml:"name"`
		WebhookConfigs []struct {
			URL          string `yaml:"url"`
			SendResolved *bool  `yaml:"send_resolved"`
		} `yaml:"webhook_configs"`
	} `yaml:"receivers"`
}

func readFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func goConst(t *testing.T, src, name string) string {
	t.Helper()
	m := regexp.MustCompile(name + `\s*=\s*"([^"]+)"`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("constant %s not found", name)
	}
	return m[1]
}

func TestWatchdogRuleMatchesDeadman(t *testing.T) {
	src := readFile(t, "internal/deadman/deadman.go")
	var rules struct {
		Groups []struct {
			Rules []struct {
				Alert       string            `yaml:"alert"`
				Expr        string            `yaml:"expr"`
				For         string            `yaml:"for"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	readYAML(t, "deploy/prometheus/rules/alerts.rules.yml", &rules)
	name, annotation := goConst(t, src, "WatchdogAlert"), goConst(t, src, "EvaluatedAtAnnotation")
	for _, g := range rules.Groups {
		for _, r := range g.Rules {
			if r.Alert != name {
				continue
			}
			if r.Expr != "vector(time())" || r.For != "" {
				t.Errorf("%s must always fire with the evaluation time as its value, got expr %q for %q", name, r.Expr, r.For)
			}
			if !strings.Contains(r.Annotations[annotation], "$value") {
				t.Errorf("annotation %s = %q does not carry the evaluation time", annotation, r.Annotations[annotation])
			}
			return
		}
	}
	t.Fatalf("no rule defines the alert %s that deadman waits for", name)
}

func TestAlertmanagerRelaysWatchdogToDeadman(t *testing.T) {
	src := readFile(t, "internal/deadman/deadman.go")
	path := regexp.MustCompile(`"POST (/[a-z]+)"`).FindStringSubmatch(src)
	if path == nil {
		t.Fatal("deadman registers no POST route")
	}

	var compose amConfig
	readYAML(t, "deploy/alertmanager/alertmanager.yml", &compose)
	var kps struct {
		Alertmanager struct {
			Config amConfig `yaml:"config"`
		} `yaml:"alertmanager"`
	}
	readYAML(t, "deploy/kind/kube-prometheus-stack.yaml", &kps)

	for where, tc := range map[string]struct {
		cfg  amConfig
		host string
	}{
		"compose": {compose, "deadman:8083"},
		// kind-up.sh installs release otel-shop into namespace shop.
		"kind": {kps.Alertmanager.Config, "otel-shop-deadman.shop:8083"},
	} {
		t.Run(where, func(t *testing.T) {
			if len(tc.cfg.Route.Routes) == 0 {
				t.Fatal("no routes")
			}
			// First, so no other route can swallow it.
			r := tc.cfg.Route.Routes[0]
			if len(r.Matchers) != 1 || r.Matchers[0] != `alertname="`+goConst(t, src, "WatchdogAlert")+`"` {
				t.Fatalf("the first route matches %v, want only the Watchdog alert", r.Matchers)
			}
			group, err := time.ParseDuration(r.GroupInterval)
			if err != nil {
				t.Fatal(err)
			}
			again, err := time.ParseDuration(r.RepeatInterval)
			if err != nil {
				t.Fatal(err)
			}
			if again >= group {
				t.Errorf("repeat_interval %s >= group_interval %s: Alertmanager skips every other heartbeat", again, group)
			}
			// An evaluation is up to 75s old when Alertmanager gets it
			// (Prometheus resends once a minute, rules run every 15s). The
			// default timeout must survive that plus two lost heartbeats.
			if worst := 75*time.Second + 3*group; worst >= 3*time.Minute {
				t.Errorf("heartbeats can be %s old, too close to the 3m timeout", worst)
			}
			for _, rec := range tc.cfg.Receivers {
				if rec.Name != r.Receiver {
					continue
				}
				if len(rec.WebhookConfigs) != 1 {
					t.Fatalf("receiver %s has %d webhooks, want 1", rec.Name, len(rec.WebhookConfigs))
				}
				hook := rec.WebhookConfigs[0]
				u, err := url.Parse(hook.URL)
				if err != nil || u.Host != tc.host || u.Path != path[1] {
					t.Errorf("webhook %s, want http://%s%s", hook.URL, tc.host, path[1])
				}
				if hook.SendResolved == nil || *hook.SendResolved {
					t.Error("send_resolved must be false: a resolved Watchdog is not a heartbeat")
				}
				return
			}
			t.Errorf("receiver %q is not defined", r.Receiver)
		})
	}
}

func TestDeadmanIsDeployed(t *testing.T) {
	var compose struct {
		Services map[string]struct {
			Ports []string `yaml:"ports"`
		} `yaml:"services"`
	}
	readYAML(t, "docker-compose.yml", &compose)
	if p := compose.Services["deadman"].Ports; len(p) != 1 || p[0] != "8083:8083" {
		t.Errorf("compose deadman ports = %v", p)
	}
	var values struct {
		Services map[string]struct {
			Enabled  bool `yaml:"enabled"`
			Replicas int  `yaml:"replicas"`
			Port     int  `yaml:"port"`
		} `yaml:"services"`
	}
	readYAML(t, "charts/otel-shop/values.yaml", &values)
	// Alertmanager's webhook reaches one replica, so a second one would
	// never hear a heartbeat and page.
	if d := values.Services["deadman"]; !d.Enabled || d.Replicas != 1 || d.Port != 8083 {
		t.Errorf("chart deadman = %+v, want enabled, 1 replica, port 8083", d)
	}
}
