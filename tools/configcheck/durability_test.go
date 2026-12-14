package configcheck

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Durable delivery: every exporter that sends to a backend (Tempo, Loki)
// queues on disk through a file_storage extension and retries without a
// deadline, and the queue directory is a volume that outlives the
// container in every deployment. Without any one of these a backend outage
// longer than the default 5-minute retry budget, or a collector restart
// during an outage, silently loses telemetry; scripts/outage-check.sh shows
// it end to end, these tests keep the pieces from drifting.

const (
	queueMount = "/var/lib/otelcol"
	queueDir   = queueMount + "/queue"
)

// Exporters that do not talk to a backend and so need no disk queue:
// prometheus is scraped (pull), debug prints, and loadbalancing hands traces
// to the samplers, which queue them on disk in front of Tempo.
var queuelessExporters = map[string]bool{"prometheus": true, "debug": true, "loadbalancing": true}

type durableCollector struct {
	Extensions map[string]struct {
		Directory       string `yaml:"directory"`
		CreateDirectory bool   `yaml:"create_directory"`
	} `yaml:"extensions"`
	Exporters map[string]struct {
		SendingQueue *struct {
			Enabled   *bool  `yaml:"enabled"`
			Storage   string `yaml:"storage"`
			QueueSize int    `yaml:"queue_size"`
		} `yaml:"sending_queue"`
		RetryOnFailure *struct {
			Enabled        *bool  `yaml:"enabled"`
			MaxElapsedTime string `yaml:"max_elapsed_time"`
		} `yaml:"retry_on_failure"`
	} `yaml:"exporters"`
	Service struct {
		Extensions []string            `yaml:"extensions"`
		Pipelines  map[string]pipeline `yaml:"pipelines"`
	} `yaml:"service"`
}

// durableExportProblems lists what keeps one collector config from
// delivering through an outage or a restart.
func durableExportProblems(where string, b []byte, wantBackends ...string) []string {
	var problems []string
	errorf := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	var cfg durableCollector
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return []string{fmt.Sprintf("%s: %v", where, err)}
	}
	used := map[string]bool{}
	for _, p := range cfg.Service.Pipelines {
		for _, e := range p.Exporters {
			if _, ok := cfg.Exporters[e]; ok { // connectors are listed as exporters too
				used[e] = true
			}
		}
	}
	for _, want := range wantBackends {
		if !used[want] {
			errorf("%s: no pipeline exports through %s", where, want)
		}
	}
	for name := range used {
		if queuelessExporters[strings.SplitN(name, "/", 2)[0]] {
			continue
		}
		e := cfg.Exporters[name]
		q := e.SendingQueue
		switch {
		case q == nil || (q.Enabled != nil && !*q.Enabled):
			errorf("%s: exporter %s has no sending queue", where, name)
			continue
		case q.Storage == "":
			errorf("%s: exporter %s queues in memory; a restart loses the backlog (set sending_queue.storage)", where, name)
		case !strings.HasPrefix(q.Storage, "file_storage"):
			errorf("%s: exporter %s queue storage %q is not a file_storage extension", where, name, q.Storage)
		case !slices.Contains(cfg.Service.Extensions, q.Storage):
			errorf("%s: exporter %s queues on %s, which service.extensions does not enable", where, name, q.Storage)
		default:
			ext, ok := cfg.Extensions[q.Storage]
			if !ok {
				errorf("%s: exporter %s queues on undefined extension %s", where, name, q.Storage)
			} else if ext.Directory != queueDir || !ext.CreateDirectory {
				errorf("%s: %s directory %q (create_directory %v), want %s created on start: it is the path every deployment mounts a volume over",
					where, q.Storage, ext.Directory, ext.CreateDirectory, queueDir)
			}
		}
		if q.QueueSize < 1000 {
			errorf("%s: exporter %s queue_size %d: too small to ride out an outage (the default is 1000)", where, name, q.QueueSize)
		}

		// The default retry budget is 5 minutes, after which a batch is
		// dropped even though the queue has room: retry until the
		// backend is back and let the queue bound the backlog.
		r := e.RetryOnFailure
		if r == nil || (r.Enabled != nil && !*r.Enabled) {
			errorf("%s: exporter %s does not retry", where, name)
			continue
		}
		if d, err := time.ParseDuration(r.MaxElapsedTime); err != nil || d != 0 {
			errorf("%s: exporter %s retry_on_failure.max_elapsed_time = %q, want 0s (retry until the backend is back)", where, name, r.MaxElapsedTime)
		}
	}
	return problems
}

func checkDurableExport(t *testing.T, where string, b []byte, wantBackends ...string) {
	t.Helper()
	for _, p := range durableExportProblems(where, b, wantBackends...) {
		t.Error(p)
	}
}

func TestBackendExportersQueueOnDisk(t *testing.T) {
	read := func(rel string) []byte {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	checkDurableExport(t, "config.yaml", read("deploy/otel-collector/config.yaml"), "otlp/tempo", "otlphttp/loki")
	checkDurableExport(t, "gateway.yaml", read("deploy/otel-collector/gateway.yaml"), "otlphttp/loki")
	checkDurableExport(t, "config.yaml+sampler.yaml", samplerConfig(t), "otlp/tempo")
}

// TestDurableExportCheckCatchesMemoryQueues runs the check on a config with
// the old in-memory defaults, so the test above cannot pass vacuously.
func TestDurableExportCheckCatchesMemoryQueues(t *testing.T) {
	old := []byte(`
exporters:
  otlp/tempo:
    endpoint: tempo:4317
service:
  pipelines:
    traces:
      exporters: [otlp/tempo]
`)
	problems := durableExportProblems("old", old, "otlp/tempo")
	if len(problems) == 0 {
		t.Fatal("an exporter without a sending queue passed the durable-export check")
	}
	t.Logf("old config rejected: %v", problems)
}

type composeVolumes struct {
	Services map[string]struct {
		Volumes []string `yaml:"volumes"`
		Deploy  struct {
			Replicas int `yaml:"replicas"`
		} `yaml:"deploy"`
	} `yaml:"services"`
	Volumes map[string]any `yaml:"volumes"`
}

// queueVolume returns the volume source mounted at queueMount ("" for an
// anonymous volume) and whether there is one.
func queueVolume(vols []string) (source string, ok bool) {
	for _, v := range vols {
		parts := strings.Split(v, ":")
		switch {
		case len(parts) == 1 && parts[0] == queueMount:
			return "", true
		case len(parts) >= 2 && parts[1] == queueMount:
			return parts[0], true
		}
	}
	return "", false
}

// TestComposeQueuesSurviveRestarts: the queue directory is a volume, never
// the container's writable layer, and collectors with replicas each get
// their own (two collectors on one queue directory would corrupt it).
func TestComposeQueuesSurviveRestarts(t *testing.T) {
	var base, scale composeVolumes
	readYAML(t, "docker-compose.yml", &base)
	readYAML(t, "docker-compose.scale-out.yml", &scale)

	src, ok := queueVolume(base.Services["otel-collector"].Volumes)
	if !ok {
		t.Fatalf("docker-compose.yml: otel-collector mounts no volume at %s", queueMount)
	}
	if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") {
		t.Errorf("docker-compose.yml: otel-collector queue is a bind mount %q; use a volume", src)
	}
	if _, declared := base.Volumes[src]; src != "" && !declared {
		t.Errorf("docker-compose.yml: volume %s is not declared", src)
	}

	for _, svc := range []string{"otel-collector", "otel-collector-sampler"} {
		s, ok := scale.Services[svc]
		if !ok {
			t.Fatalf("docker-compose.scale-out.yml: no %s service", svc)
		}
		src, ok := queueVolume(s.Volumes)
		if !ok {
			t.Errorf("docker-compose.scale-out.yml: %s does not mount its own volume at %s (it would share the base file's named volume)", svc, queueMount)
			continue
		}
		if s.Deploy.Replicas > 1 && src != "" {
			t.Errorf("docker-compose.scale-out.yml: %s has %d replicas on one named volume %q; use an anonymous volume per replica", svc, s.Deploy.Replicas, src)
		}
	}
}

type k8sDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Name         string `yaml:"name"`
					VolumeMounts []struct {
						Name      string `yaml:"name"`
						MountPath string `yaml:"mountPath"`
					} `yaml:"volumeMounts"`
				} `yaml:"containers"`
				Volumes []struct {
					Name     string `yaml:"name"`
					EmptyDir *struct {
						SizeLimit string `yaml:"sizeLimit"`
					} `yaml:"emptyDir"`
				} `yaml:"volumes"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// TestChartQueuesSurviveContainerRestarts checks the rendered manifest: the
// collector mounts a size-capped emptyDir at the queue path, so an OOM kill
// or crash keeps the backlog (the root filesystem would lose it).
func TestChartQueuesSurviveContainerRestarts(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "deploy/k8s/otel-shop.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	collectors := 0
	for {
		var d k8sDoc
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if d.Kind != "Deployment" {
			continue
		}
		spec := d.Spec.Template.Spec
		for _, c := range spec.Containers {
			if c.Name != "otel-collector" {
				continue
			}
			collectors++
			vol := ""
			for _, m := range c.VolumeMounts {
				if m.MountPath == queueMount {
					vol = m.Name
				}
			}
			if vol == "" {
				t.Errorf("%s: otel-collector mounts nothing at %s; the queue would live in the container's filesystem", d.Metadata.Name, queueMount)
				continue
			}
			for _, v := range spec.Volumes {
				if v.Name != vol {
					continue
				}
				if v.EmptyDir == nil {
					t.Errorf("%s: volume %s is not an emptyDir", d.Metadata.Name, vol)
				} else if v.EmptyDir.SizeLimit == "" {
					t.Errorf("%s: emptyDir %s has no sizeLimit; a long outage could fill the node's disk", d.Metadata.Name, vol)
				}
			}
		}
	}
	if collectors == 0 {
		t.Fatal("no otel-collector container in deploy/k8s/otel-shop.yaml")
	}
}
