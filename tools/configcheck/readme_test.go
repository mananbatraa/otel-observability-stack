package configcheck

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The README is the operator's reference for alerts and configuration.
// These tests keep it honest: every alert any ruler can fire has a row in
// the README's alert table, and every environment variable the services or
// the collector read is documented in its configuration tables.

// readmeSection returns the README text under heading, up to the next
// heading of the same or a higher level.
func readmeSection(t *testing.T, heading string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	start := strings.Index(text, "\n"+heading+"\n")
	if start < 0 {
		t.Fatalf("README has no %q heading", heading)
	}
	level := strings.SplitN(heading, " ", 2)[0]
	rest := text[start+len(heading)+2:]
	for i := 0; i < len(rest); {
		j := strings.Index(rest[i:], "\n#")
		if j < 0 {
			break
		}
		line := rest[i+j+1:]
		hashes := line[:strings.IndexFunc(line, func(r rune) bool { return r != '#' })]
		if len(hashes) <= len(level) {
			return rest[:i+j]
		}
		i += j + 1
	}
	return rest
}

var firstCodeCell = regexp.MustCompile("(?m)^\\| `([A-Za-z0-9_]+)`")

func tableNames(section string) map[string]bool {
	names := map[string]bool{}
	for _, m := range firstCodeCell.FindAllStringSubmatch(section, -1) {
		names[m[1]] = true
	}
	return names
}

func TestReadmeListsEveryAlert(t *testing.T) {
	documented := tableNames(readmeSection(t, "## SLOs and alerting"))

	alertLine := regexp.MustCompile(`(?m)^\s*- alert: (\S+)`)
	var files []string
	for _, glob := range []string{
		"deploy/prometheus/rules/*.yml",
		"deploy/loki/rules/*.yml",
	} {
		m, err := filepath.Glob(filepath.Join(root, glob))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) < 3 {
		t.Fatalf("expected Prometheus and Loki rule files, found %v", files)
	}
	seen := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range alertLine.FindAllStringSubmatch(string(b), -1) {
			seen[m[1]] = true
		}
	}
	if len(seen) < 10 {
		t.Fatalf("found only %d alerts; is the rule pattern still right?", len(seen))
	}
	for _, name := range sortedKeys(seen) {
		if !documented[name] {
			t.Errorf("alert %s is not in the README's alert table", name)
		}
	}
	for _, name := range sortedKeys(documented) {
		if !seen[name] {
			t.Errorf("README alert table lists %s, which no rule defines", name)
		}
	}
}

// envReads matches the ways the Go code reads its environment: the config
// loader's typed readers, config.String and the load generator's helpers.
var envReads = regexp.MustCompile(`(?:r\.(?:str|float|duration|level|int)|config\.(?:String|Duration)\(nil,|env(?:Float|Duration))\(?\s*"([A-Z][A-Z0-9_]+)"`)

// collectorEnv matches ${env:NAME} and ${env:NAME:-default} in collector configs.
var collectorEnv = regexp.MustCompile(`\$\{env:([A-Z][A-Z0-9_]+)`)

// runtimeEnv is set by the container runtime, not by an operator.
var runtimeEnv = map[string]bool{"HOSTNAME": true}

func TestReadmeDocumentsEveryEnvVar(t *testing.T) {
	config := readmeSection(t, "## Configuration")
	documented := map[string]bool{}
	for _, m := range regexp.MustCompile("`([A-Z][A-Z0-9_]+)`").FindAllStringSubmatch(config, -1) {
		documented[m[1]] = true
	}

	read := map[string]string{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range envReads.FindAllStringSubmatch(string(b), -1) {
				read[m[1]] = path
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	collectors, err := filepath.Glob(filepath.Join(root, "deploy/otel-collector/*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range collectors {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range collectorEnv.FindAllStringSubmatch(string(b), -1) {
			if !runtimeEnv[m[1]] {
				read[m[1]] = f
			}
		}
	}
	// Sanity: the scan must find the variables we know exist, or the
	// patterns have silently stopped matching.
	for _, must := range []string{"TELEMETRY_EXPORTER", "SHUTDOWN_DRAIN_DELAY", "RPS", "TAIL_SAMPLING_PERCENT", "DEADMAN_TIMEOUT"} {
		if _, ok := read[must]; !ok {
			t.Fatalf("scan did not find %s; update envReads/collectorEnv", must)
		}
	}
	names := make([]string, 0, len(read))
	for k := range read {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		if !documented[name] {
			rel, _ := filepath.Rel(root, read[name])
			t.Errorf("%s (read in %s) is not documented in the README's Configuration section", name, rel)
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
