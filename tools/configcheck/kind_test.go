package configcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// readYAML loads a YAML file relative to the repository root into v.
func readYAML(t *testing.T, rel string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
}

// The kind values (deploy/kind) wire the upstream charts to the otel-shop
// chart by names, labels and UIDs that no single tool checks: a typo there
// only shows up as a dashboard with "datasource not found" or rules that
// silently never load. These tests pin each of those joins.

type kpsValues struct {
	Prometheus struct {
		PrometheusSpec struct {
			ServiceMonitorSelectorNilUsesHelmValues *bool `yaml:"serviceMonitorSelectorNilUsesHelmValues"`
			RuleSelectorNilUsesHelmValues           *bool `yaml:"ruleSelectorNilUsesHelmValues"`
			EnableRemoteWriteReceiver               bool  `yaml:"enableRemoteWriteReceiver"`
		} `yaml:"prometheusSpec"`
	} `yaml:"prometheus"`
	Grafana struct {
		Sidecar struct {
			Datasources struct {
				UID                         string `yaml:"uid"`
				ExemplarTraceIDDestinations struct {
					DatasourceUID string `yaml:"datasourceUid"`
				} `yaml:"exemplarTraceIdDestinations"`
				Alertmanager struct {
					UID string `yaml:"uid"`
				} `yaml:"alertmanager"`
			} `yaml:"datasources"`
			Dashboards struct {
				Label            string `yaml:"label"`
				LabelValue       string `yaml:"labelValue"`
				SearchNamespace  string `yaml:"searchNamespace"`
				FolderAnnotation string `yaml:"folderAnnotation"`
			} `yaml:"dashboards"`
		} `yaml:"sidecar"`
		AdditionalDataSources []struct {
			UID      string         `yaml:"uid"`
			URL      string         `yaml:"url"`
			JSONData map[string]any `yaml:"jsonData"`
		} `yaml:"additionalDataSources"`
	} `yaml:"grafana"`
}

type lokiValues struct {
	Loki struct {
		AuthEnabled *bool `yaml:"auth_enabled"`
		RulerConfig struct {
			Storage struct {
				Type  string `yaml:"type"`
				Local struct {
					Directory string `yaml:"directory"`
				} `yaml:"local"`
			} `yaml:"storage"`
			AlertmanagerURL string `yaml:"alertmanager_url"`
			RemoteWrite     struct {
				Enabled bool `yaml:"enabled"`
				Clients map[string]struct {
					URL string `yaml:"url"`
				} `yaml:"clients"`
			} `yaml:"remote_write"`
		} `yaml:"rulerConfig"`
	} `yaml:"loki"`
	Sidecar struct {
		Rules struct {
			Enabled         bool   `yaml:"enabled"`
			Label           string `yaml:"label"`
			Folder          string `yaml:"folder"`
			SearchNamespace string `yaml:"searchNamespace"`
		} `yaml:"rules"`
	} `yaml:"sidecar"`
}

type shopChartValues struct {
	Collector struct {
		TempoEndpoint string `yaml:"tempoEndpoint"`
		LokiEndpoint  string `yaml:"lokiEndpoint"`
	} `yaml:"collector"`
	LokiRules struct {
		Labels      map[string]string `yaml:"labels"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"lokiRules"`
	GrafanaDashboards struct {
		Labels map[string]string `yaml:"labels"`
		Folder string            `yaml:"folder"`
	} `yaml:"grafanaDashboards"`
}

func TestKindGrafanaDatasourcesMatchCompose(t *testing.T) {
	var v kpsValues
	readYAML(t, "deploy/kind/kube-prometheus-stack.yaml", &v)
	ds := v.Grafana.Sidecar.Datasources
	kind := map[string]bool{ds.UID: true, ds.Alertmanager.UID: true}
	for _, d := range v.Grafana.AdditionalDataSources {
		kind[d.UID] = true
	}
	// The dashboards are shared with compose, so the cluster's Grafana must
	// offer exactly the datasource UIDs compose provisions.
	for uid := range provisionedUIDs(t) {
		if !kind[uid] {
			t.Errorf("kind Grafana has no datasource with uid %q (dashboards use it)", uid)
		}
	}
	if ds.ExemplarTraceIDDestinations.DatasourceUID != "tempo" {
		t.Errorf("exemplars should link to tempo, got %q", ds.ExemplarTraceIDDestinations.DatasourceUID)
	}
	for _, d := range v.Grafana.AdditionalDataSources {
		b, _ := yaml.Marshal(d.JSONData)
		for _, line := range strings.Split(string(b), "\n") {
			if _, ref, ok := strings.Cut(line, "datasourceUid: "); ok && !kind[strings.TrimSpace(ref)] {
				t.Errorf("datasource %s links to unknown uid %q", d.UID, ref)
			}
		}
		if !strings.Contains(d.URL, ".observability:") {
			t.Errorf("datasource %s should point into the observability namespace, got %s", d.UID, d.URL)
		}
	}
}

func TestKindSidecarsPickUpChartConfigMaps(t *testing.T) {
	var kps kpsValues
	readYAML(t, "deploy/kind/kube-prometheus-stack.yaml", &kps)
	var loki lokiValues
	readYAML(t, "deploy/kind/loki.yaml", &loki)
	var chart shopChartValues
	readYAML(t, "charts/otel-shop/values.yaml", &chart)

	dash := kps.Grafana.Sidecar.Dashboards
	if got := chart.GrafanaDashboards.Labels[dash.Label]; got != dash.LabelValue {
		t.Errorf("dashboard ConfigMaps carry %s=%q, Grafana sidecar wants %q", dash.Label, got, dash.LabelValue)
	}
	if dash.SearchNamespace != "ALL" {
		t.Errorf("Grafana sidecar must search all namespaces (shop is in its own), got %q", dash.SearchNamespace)
	}
	if dash.FolderAnnotation != "grafana_folder" || chart.GrafanaDashboards.Folder == "" {
		t.Errorf("dashboard folder annotation mismatch: sidecar %q, chart folder %q", dash.FolderAnnotation, chart.GrafanaDashboards.Folder)
	}

	r := loki.Sidecar.Rules
	if !r.Enabled {
		t.Fatal("Loki rules sidecar is disabled")
	}
	// Found by the kind job: by default the sidecar only watches Loki's own
	// namespace and never sees the shop's rule ConfigMaps.
	if r.SearchNamespace != "ALL" {
		t.Errorf("Loki rules sidecar must search all namespaces, got %q", r.SearchNamespace)
	}
	if _, ok := chart.LokiRules.Labels[r.Label]; !ok {
		t.Errorf("Loki rule ConfigMaps lack the sidecar label %q (have %v)", r.Label, chart.LokiRules.Labels)
	}
	// With auth off the tenant is "fake": the sidecar must write the rules
	// into <ruler local directory>/fake, inside the folder it mounts.
	if loki.Loki.AuthEnabled == nil || *loki.Loki.AuthEnabled {
		t.Error("kind Loki must run with auth_enabled: false (single tenant \"fake\")")
	}
	st := loki.Loki.RulerConfig.Storage
	want := st.Local.Directory + "/fake"
	if st.Type != "local" || st.Local.Directory != r.Folder {
		t.Errorf("ruler storage %s:%s must be the sidecar folder %s", st.Type, st.Local.Directory, r.Folder)
	}
	if got := chart.LokiRules.Annotations["k8s-sidecar-target-directory"]; got != want {
		t.Errorf("Loki rule ConfigMaps target %q, ruler reads tenant rules from %q", got, want)
	}
}

func TestKindRulesReachPrometheusAndAlertmanager(t *testing.T) {
	var kps kpsValues
	readYAML(t, "deploy/kind/kube-prometheus-stack.yaml", &kps)
	var loki lokiValues
	readYAML(t, "deploy/kind/loki.yaml", &loki)

	spec := kps.Prometheus.PrometheusSpec
	if spec.RuleSelectorNilUsesHelmValues == nil || *spec.RuleSelectorNilUsesHelmValues {
		t.Error("Prometheus would only load PrometheusRules labelled for the kps release, not the shop's")
	}
	if spec.ServiceMonitorSelectorNilUsesHelmValues == nil || *spec.ServiceMonitorSelectorNilUsesHelmValues {
		t.Error("Prometheus would ignore the collector's ServiceMonitor")
	}
	if !spec.EnableRemoteWriteReceiver {
		t.Error("Loki ruler recording rules need Prometheus' remote-write receiver")
	}
	rc := loki.Loki.RulerConfig
	if !strings.HasPrefix(rc.AlertmanagerURL, "http://kps-alertmanager.observability:9093") {
		t.Errorf("Loki ruler alertmanager_url %q is not the kps Alertmanager", rc.AlertmanagerURL)
	}
	if !rc.RemoteWrite.Enabled || len(rc.RemoteWrite.Clients) == 0 {
		t.Fatal("Loki ruler remote write is off")
	}
	for name, c := range rc.RemoteWrite.Clients {
		if c.URL != "http://kps-prometheus.observability:9090/api/v1/write" {
			t.Errorf("remote write client %s: %q is not the kps Prometheus", name, c.URL)
		}
	}
}

func TestKindCollectorExportsToBackends(t *testing.T) {
	var shop shopChartValues
	readYAML(t, "deploy/kind/otel-shop.yaml", &shop)
	var tempo struct {
		Tempo struct {
			Receivers struct {
				OTLP struct {
					Protocols struct {
						GRPC struct {
							Endpoint string `yaml:"endpoint"`
						} `yaml:"grpc"`
					} `yaml:"protocols"`
				} `yaml:"otlp"`
			} `yaml:"receivers"`
		} `yaml:"tempo"`
	}
	readYAML(t, "deploy/kind/tempo.yaml", &tempo)

	_, port, _ := strings.Cut(tempo.Tempo.Receivers.OTLP.Protocols.GRPC.Endpoint, ":")
	if want := "tempo.observability:" + port; shop.Collector.TempoEndpoint != want {
		t.Errorf("collector exports traces to %q, Tempo listens on %q", shop.Collector.TempoEndpoint, want)
	}
	if shop.Collector.LokiEndpoint != "http://loki.observability:3100/otlp" {
		t.Errorf("collector exports logs to %q, want the Loki service's /otlp", shop.Collector.LokiEndpoint)
	}
}

// The kubelet refuses to start a runAsNonRoot container whose user it
// cannot verify: either the pod sets runAsUser or the image USER is numeric.
// (Found by the kind CI job: distroless "nonroot" is a name, not a UID.)
func TestNonRootIsVerifiable(t *testing.T) {
	var v struct {
		PodSecurityContext struct {
			RunAsNonRoot bool `yaml:"runAsNonRoot"`
			RunAsUser    int  `yaml:"runAsUser"`
		} `yaml:"podSecurityContext"`
	}
	readYAML(t, "charts/otel-shop/values.yaml", &v)
	if v.PodSecurityContext.RunAsNonRoot && v.PodSecurityContext.RunAsUser <= 0 {
		t.Error("chart sets runAsNonRoot without a non-zero runAsUser")
	}
	b, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	var user string
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "USER "); ok {
			user = strings.TrimSpace(rest)
		}
	}
	uid, _, _ := strings.Cut(user, ":")
	if uid == "" || strings.Trim(uid, "0123456789") != "" || uid == "0" {
		t.Errorf("final image USER %q must be a numeric non-root UID", user)
	}
}
