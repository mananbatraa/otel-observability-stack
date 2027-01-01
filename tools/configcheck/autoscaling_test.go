package configcheck

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// collector.scaleOut.autoscaling puts a HorizontalPodAutoscaler on the
// sampler tier, and drainSeconds keeps a removed sampler receiving until
// the gateways have stopped sending to it. scripts/autoscale-check.sh
// proves both on kind; these tests pin the rendered objects and the timing.

type scaleDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Replicas       *int `yaml:"replicas"`
		MinReplicas    int  `yaml:"minReplicas"`
		MaxReplicas    int  `yaml:"maxReplicas"`
		ScaleTargetRef struct {
			Kind string `yaml:"kind"`
			Name string `yaml:"name"`
		} `yaml:"scaleTargetRef"`
		Template struct {
			Spec struct {
				Grace      int `yaml:"terminationGracePeriodSeconds"`
				Containers []struct {
					Lifecycle struct {
						PreStop struct {
							Sleep struct {
								Seconds int `yaml:"seconds"`
							} `yaml:"sleep"`
						} `yaml:"preStop"`
					} `yaml:"lifecycle"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

func (d scaleDoc) drain() int {
	if len(d.Spec.Template.Spec.Containers) == 0 {
		return 0
	}
	return d.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds
}

// renderScale renders the chart and returns its workloads and HPAs by
// "Kind/name", or helm's error output.
func renderScale(t *testing.T, args ...string) (map[string]scaleDoc, string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not on PATH")
		}
		t.Skip("helm is not on PATH")
	}
	cmd := exec.Command("helm", append([]string{"template", "t", filepath.Join(root, "charts/otel-shop")}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, stderr.String()
	}
	docs := map[string]scaleDoc{}
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var d scaleDoc
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs, ""
		} else if err != nil {
			t.Fatal(err)
		}
		docs[d.Kind+"/"+d.Metadata.Name] = d
	}
}

func set(values ...string) []string {
	var args []string
	for _, v := range values {
		args = append(args, "--set", v)
	}
	return args
}

const (
	scaleOutOn    = "collector.scaleOut.enabled=true"
	persistenceOn = "collector.queueStorage.persistence.enabled=true"
	autoscalingOn = "collector.scaleOut.autoscaling.enabled=true"
	samplerName   = "t-otel-shop-collector-sampler"
	gatewayName   = "t-otel-shop-collector"
)

func TestSamplerAutoscaler(t *testing.T) {
	for name, args := range map[string][]string{
		"values":      set(scaleOutOn, persistenceOn, autoscalingOn),
		"kind values": {"-f", filepath.Join(root, "deploy/kind/otel-shop.yaml")},
	} {
		t.Run(name, func(t *testing.T) {
			docs, msg := renderScale(t, args...)
			if msg != "" {
				t.Fatal(msg)
			}
			hpa, ok := docs["HorizontalPodAutoscaler/"+samplerName]
			if !ok {
				t.Fatal("no HorizontalPodAutoscaler for the samplers")
			}
			ref := hpa.Spec.ScaleTargetRef
			sampler, ok := docs[ref.Kind+"/"+ref.Name]
			if !ok || ref.Name != samplerName {
				t.Fatalf("the HPA targets %s/%s, which is not the sampler tier", ref.Kind, ref.Name)
			}
			if sampler.Spec.Replicas != nil {
				t.Error("the sampler StatefulSet sets replicas: every helm upgrade would undo the autoscaler")
			}
			if gw := docs["StatefulSet/"+gatewayName]; gw.Spec.Replicas == nil {
				t.Error("the gateways lost their replica count")
			}
		})
	}
}

func TestSamplerReplicasAreFixedWithoutAutoscaler(t *testing.T) {
	docs, msg := renderScale(t, set(scaleOutOn, "collector.scaleOut.samplers=4")...)
	if msg != "" {
		t.Fatal(msg)
	}
	if _, ok := docs["HorizontalPodAutoscaler/"+samplerName]; ok {
		t.Error("an HPA is rendered with autoscaling off")
	}
	if r := docs["Deployment/"+samplerName].Spec.Replicas; r == nil || *r != 4 {
		t.Errorf("sampler replicas = %v, want 4", r)
	}
}

func TestSamplerAutoscalerRefusesUnsafeValues(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		values     []string
	}{
		{"single collector", "collector.scaleOut.enabled=true", []string{persistenceOn, autoscalingOn}},
		{"emptyDir queues", "persistence.enabled=true", []string{scaleOutOn, autoscalingOn}},
		{"max below min", "minSamplers <= maxSamplers", []string{scaleOutOn, persistenceOn, autoscalingOn,
			"collector.scaleOut.autoscaling.maxSamplers=1"}},
		{"no CPU request", "resources.requests.cpu", []string{scaleOutOn, persistenceOn, autoscalingOn,
			"collector.resources.requests.cpu=null"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, msg := renderScale(t, set(tc.values...)...); !strings.Contains(msg, tc.want) {
				t.Errorf("helm template said %q, want an error naming %q", msg, tc.want)
			}
		})
	}
}

// The drain must outlast everything that can still bring a trace to the
// terminating sampler, plus the time it takes to decide the last one.
func TestSamplerDrainOutlastsRouting(t *testing.T) {
	const coreDNSTTL = 30 * time.Second // kubeadm's (and kind's) Corefile: ttl 30, cache 30

	var gw struct {
		Exporters struct {
			LB struct {
				Resolver struct {
					DNS struct {
						Interval string `yaml:"interval"`
					} `yaml:"dns"`
				} `yaml:"resolver"`
			} `yaml:"loadbalancing"`
		} `yaml:"exporters"`
	}
	var col struct {
		Processors struct {
			TS struct {
				DecisionWait string `yaml:"decision_wait"`
			} `yaml:"tail_sampling"`
		} `yaml:"processors"`
	}
	for f, v := range map[string]any{"gateway.yaml": &gw, "config.yaml": &col} {
		b, err := os.ReadFile(filepath.Join(root, "deploy/otel-collector", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, v); err != nil {
			t.Fatal(err)
		}
	}
	interval, err := time.ParseDuration(gw.Exporters.LB.Resolver.DNS.Interval)
	if err != nil {
		t.Fatal(err)
	}
	wait, err := time.ParseDuration(col.Processors.TS.DecisionWait)
	if err != nil {
		t.Fatal(err)
	}
	need := int((coreDNSTTL + interval + wait).Seconds())

	docs, msg := renderScale(t, append(set(scaleOutOn), "--kube-version", "1.33.0")...)
	if msg != "" {
		t.Fatal(msg)
	}
	s := docs["Deployment/"+samplerName]
	if s.drain() < need {
		t.Errorf("samplers drain for %ds, want at least %ds (DNS TTL + resolver interval + decision_wait)", s.drain(), need)
	}
	if grace := s.Spec.Template.Spec.Grace; grace <= s.drain() {
		t.Errorf("terminationGracePeriodSeconds %d leaves no time to shut down after a %ds drain", grace, s.drain())
	}
	if d := docs["Deployment/"+gatewayName].drain(); d != 0 {
		t.Errorf("gateways drain for %ds; nothing routes to them by pod", d)
	}

	// The API server rejects a preStop hook it does not know.
	for _, args := range [][]string{
		append(set(scaleOutOn), "--kube-version", "1.29.4"),
		set(scaleOutOn, "collector.scaleOut.drainSeconds=0"),
	} {
		docs, msg := renderScale(t, args...)
		if msg != "" {
			t.Fatal(msg)
		}
		if s := docs["Deployment/"+samplerName]; s.drain() != 0 || s.Spec.Template.Spec.Grace != 0 {
			t.Errorf("%v: drain hook rendered", args)
		}
	}
}
