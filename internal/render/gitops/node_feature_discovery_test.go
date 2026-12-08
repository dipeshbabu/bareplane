package gitops

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

func nodeFeatureFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/node-feature-discovery-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedNodeFeatureFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(nodeFeatureFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/node-feature-discovery/") && !strings.HasPrefix(name, "examples/gitops/node-feature-discovery-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_NFD_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("node feature discovery fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 7 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestNodeFeatureDiscoveryIsPinnedAndOnlyLabelsNvidiaDisplayControllers(t *testing.T) {
	data, err := assets.ReadFile("assets/node-feature-discovery/upstream.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))); got != "ab9cd04a8779f4cfe7448356cfd10ca1e4fd74245ed524794aad57822ca84b77" {
		t.Fatalf("node feature discovery payload is not the reviewed curation: %s", got)
	}
	files, err := Render(nodeFeatureFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	workloads := 0
	for _, name := range []string{"components/node-feature-discovery/upstream.yaml", "components/node-feature-discovery/rules.yaml"} {
		decoder := yaml.NewDecoder(bytes.NewReader(files[name]))
		for {
			var obj map[string]any
			if err := decoder.Decode(&obj); err != nil {
				break
			}
			annotations, _ := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
			if annotations["bareplane.io/cluster"] != "lab" || annotations["bareplane.io/component"] != "node-feature-discovery" {
				t.Fatalf("%v lacks ownership annotations", obj["kind"])
			}
			if obj["kind"] == "Deployment" || obj["kind"] == "DaemonSet" {
				workloads++
				pod := obj["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
				for _, container := range pod["containers"].([]any) {
					if !strings.Contains(container.(map[string]any)["image"].(string), "@sha256:") {
						t.Fatal("node feature discovery image is not digest pinned")
					}
				}
			}
		}
	}
	if workloads != 3 {
		t.Fatalf("expected master, worker and garbage collector workloads, got %d", workloads)
	}
	rule := string(files["components/node-feature-discovery/rules.yaml"])
	for _, expected := range []string{"bareplane.io/nvidia-gpu: 'true'", "feature: pci.device", "['10de']", "['0300', '0302']"} {
		if !strings.Contains(rule, expected) {
			t.Fatalf("GPU rule lacks %q", expected)
		}
	}
}

func TestNodeFeatureDiscoveryAloneKeepsAIProfileUnavailable(t *testing.T) {
	cfg := nodeFeatureFixture(t)
	cfg.Spec.Profiles = []string{"ai"}
	if _, err := Render(cfg); err == nil {
		t.Fatal("ai profile must stay unavailable until GPU passthrough-to-workload is verified")
	}
	cfg = nodeFeatureFixture(t)
	cfg.Spec.Components.Enabled = nil
	files, err := Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for name := range files {
		if strings.HasPrefix(name, "components/node-feature-discovery/") || strings.HasSuffix(name, "applications/node-feature-discovery.yaml") {
			t.Fatal("node feature discovery must stay opt-in", name)
		}
	}
}
