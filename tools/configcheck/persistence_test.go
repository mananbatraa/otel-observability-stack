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

	"gopkg.in/yaml.v3"
)

// With collector.queueStorage.persistence.enabled the chart runs each
// collector tier as a StatefulSet with one PersistentVolumeClaim per pod at
// the queue path, so the on-disk export queue survives the pod itself
// (rollout, eviction, node drain), not just a container restart. The kind
// CI job turns it on and scripts/outage-check.sh deletes every collector
// pod during a backend outage there; these tests pin the rendered objects.

type stsDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		ServiceName         string `yaml:"serviceName"`
		PodManagementPolicy string `yaml:"podManagementPolicy"`
		RetentionPolicy     *struct {
			WhenScaled  string `yaml:"whenScaled"`
			WhenDeleted string `yaml:"whenDeleted"`
		} `yaml:"persistentVolumeClaimRetentionPolicy"`
		Template struct {
			Spec struct {
				SecurityContext struct {
					RunAsGroup          *int   `yaml:"runAsGroup"`
					FSGroup             *int   `yaml:"fsGroup"`
					FSGroupChangePolicy string `yaml:"fsGroupChangePolicy"`
				} `yaml:"securityContext"`
				Containers []struct {
					Name         string `yaml:"name"`
					VolumeMounts []struct {
						Name      string `yaml:"name"`
						MountPath string `yaml:"mountPath"`
					} `yaml:"volumeMounts"`
				} `yaml:"containers"`
				Volumes []struct {
					Name string `yaml:"name"`
				} `yaml:"volumes"`
			} `yaml:"spec"`
		} `yaml:"template"`
		VolumeClaimTemplates []struct {
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				AccessModes      []string `yaml:"accessModes"`
				StorageClassName string   `yaml:"storageClassName"`
				Resources        struct {
					Requests map[string]string `yaml:"requests"`
				} `yaml:"resources"`
			} `yaml:"spec"`
		} `yaml:"volumeClaimTemplates"`
	} `yaml:"spec"`
}

// helmTemplate renders the chart. CI's config job installs helm before it
// runs these tests, so there a missing helm is a failure, not a skip.
func helmTemplate(t *testing.T, args ...string) []stsDoc {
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
		t.Fatalf("helm template %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	var docs []stsDoc
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var d stsDoc
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, d)
	}
	return docs
}

func isCollector(d stsDoc) bool {
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == "otel-collector" {
			return true
		}
	}
	return false
}

// persistentQueueProblems lists what keeps a collector workload's queue
// from surviving its pod.
func persistentQueueProblems(d stsDoc, services map[string]bool, wantClass string) []string {
	var p []string
	name := d.Kind + " " + d.Metadata.Name
	if d.Kind != "StatefulSet" {
		return []string{name + ": a collector with persistent queues must be a StatefulSet (a Deployment's pods cannot each keep a claim)"}
	}
	s := d.Spec
	if !services[s.ServiceName] {
		p = append(p, name+": serviceName "+s.ServiceName+" is not a Service in the chart")
	}
	if s.PodManagementPolicy != "Parallel" {
		p = append(p, name+": podManagementPolicy should be Parallel, collectors do not depend on each other")
	}
	if s.RetentionPolicy == nil || s.RetentionPolicy.WhenScaled != "Retain" {
		p = append(p, name+": scaling down must keep the removed pods' claims (whenScaled: Retain), or their backlog is deleted")
	}
	sc := s.Template.Spec.SecurityContext
	if sc.FSGroup == nil || sc.RunAsGroup == nil || *sc.FSGroup != *sc.RunAsGroup {
		p = append(p, name+": fsGroup must be the collector's runAsGroup, or the non-root collector cannot write a fresh volume")
	}
	vol := ""
	for _, c := range s.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if c.Name == "otel-collector" && m.MountPath == queueMount {
				vol = m.Name
			}
		}
	}
	if vol == "" {
		return append(p, name+": nothing mounted at "+queueMount)
	}
	for _, v := range s.Template.Spec.Volumes {
		if v.Name == vol {
			p = append(p, name+": pod volume "+vol+" shadows the claim template; the queue would not be persistent")
		}
	}
	found := false
	for _, c := range s.VolumeClaimTemplates {
		if c.Metadata.Name != vol {
			continue
		}
		found = true
		if len(c.Spec.AccessModes) != 1 || c.Spec.AccessModes[0] != "ReadWriteOnce" {
			p = append(p, name+": queue claim should be ReadWriteOnce (one collector per queue directory)")
		}
		if c.Spec.Resources.Requests["storage"] == "" {
			p = append(p, name+": queue claim requests no storage")
		}
		if c.Spec.StorageClassName != wantClass {
			p = append(p, name+": storageClassName "+c.Spec.StorageClassName+", want "+wantClass)
		}
	}
	if !found {
		p = append(p, name+": no volumeClaimTemplate named "+vol)
	}
	return p
}

func TestChartPersistentQueuesSurvivePods(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantClass string
		want      int
	}{
		{"single", []string{"--set", "collector.queueStorage.persistence.enabled=true"}, "", 1},
		{"scale-out", []string{"--set", "collector.queueStorage.persistence.enabled=true",
			"--set", "collector.scaleOut.enabled=true",
			"--set", "collector.queueStorage.persistence.storageClassName=fast-ssd"}, "fast-ssd", 2},
		{"kind values", []string{"-f", filepath.Join(root, "deploy/kind/otel-shop.yaml")}, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := helmTemplate(t, tc.args...)
			services := map[string]bool{}
			for _, d := range docs {
				if d.Kind == "Service" {
					services[d.Metadata.Name] = true
				}
			}
			n := 0
			for _, d := range docs {
				if !isCollector(d) {
					continue
				}
				n++
				for _, p := range persistentQueueProblems(d, services, tc.wantClass) {
					t.Error(p)
				}
			}
			if n != tc.want {
				t.Errorf("rendered %d collector workloads, want %d", n, tc.want)
			}
		})
	}
}

// The default stays a Deployment on a size-capped emptyDir (needs no
// StorageClass), and the check above rejects it, so it cannot pass vacuously.
func TestPersistentQueueCheckRejectsEmptyDir(t *testing.T) {
	docs := helmTemplate(t, "--set", "collector.scaleOut.enabled=true")
	n := 0
	for _, d := range docs {
		if !isCollector(d) {
			continue
		}
		n++
		if d.Kind != "Deployment" {
			t.Errorf("%s: default render is a %s, want Deployment", d.Metadata.Name, d.Kind)
		}
		if len(persistentQueueProblems(d, nil, "")) == 0 {
			t.Errorf("%s: the persistence check accepts an emptyDir collector", d.Metadata.Name)
		}
	}
	if n != 2 {
		t.Fatalf("rendered %d collector workloads, want 2", n)
	}
}

// Uninstalling deletes the claims unless retainOnUninstall is set.
func TestChartPersistentQueueRetentionOnUninstall(t *testing.T) {
	for _, tc := range []struct {
		retain string
		want   string
	}{{"false", "Delete"}, {"true", "Retain"}} {
		docs := helmTemplate(t, "--set", "collector.queueStorage.persistence.enabled=true",
			"--set", "collector.queueStorage.persistence.retainOnUninstall="+tc.retain)
		for _, d := range docs {
			if !isCollector(d) {
				continue
			}
			if rp := d.Spec.RetentionPolicy; rp == nil || rp.WhenDeleted != tc.want {
				t.Errorf("retainOnUninstall=%s: %s whenDeleted = %v, want %s", tc.retain, d.Metadata.Name, rp, tc.want)
			}
		}
	}
}
