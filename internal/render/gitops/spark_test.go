package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

func sparkFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/spark-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedSparkFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(sparkFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/spark/") && !strings.HasPrefix(name, "examples/gitops/spark-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_SPARK_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("spark fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 5 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestSparkNamespaceIsRestrictedQuotaBoundAndLeastPrivilege(t *testing.T) {
	files, err := Render(sparkFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/spark/resources.yaml"])
	for _, expected := range []string{
		"pod-security.kubernetes.io/enforce: restricted", "kind: ResourceQuota", "requests.cpu: \"2\"", "limits.memory: 4Gi",
		"spark.kubernetes.container.image " + SparkImage, "spark.kubernetes.authenticate.driver.serviceAccountName spark-driver",
		"spark.kubernetes.namespace data-spark", "kind: LimitRange", "name: spark-submit", "name: spark-driver",
	} {
		if !strings.Contains(payload, expected) {
			t.Fatalf("spark payload lacks %q", expected)
		}
	}
	if strings.Contains(payload, "ClusterRole") || strings.Contains(payload, "secrets") {
		t.Fatal("spark identities must stay namespace-scoped and never read Secrets")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(files["components/spark/resources.yaml"]))
	for {
		var obj map[string]any
		if err := decoder.Decode(&obj); err != nil {
			break
		}
		if obj["kind"] != "ConfigMap" {
			continue
		}
		data := obj["data"].(map[string]any)
		for name, automount := range map[string]bool{"driver-template.yaml": true, "executor-template.yaml": false} {
			var template map[string]any
			if err := yaml.Unmarshal([]byte(data[name].(string)), &template); err != nil {
				t.Fatal(err)
			}
			spec := template["spec"].(map[string]any)
			if spec["automountServiceAccountToken"] != automount || spec["securityContext"].(map[string]any)["runAsNonRoot"] != true {
				t.Fatalf("%s does not satisfy restricted pods with least API access", name)
			}
		}
	}
	example, err := os.ReadFile("../../../examples/spark-pi-job.yaml")
	if err != nil || !strings.Contains(string(example), SparkImage) || !strings.Contains(string(example), "spark-examples_2.13-"+SparkVersion+".jar") {
		t.Fatal("the documented SparkPi Job must use the pinned Spark image and its bundled examples", err)
	}
}

func TestSparkQuotaBounds(t *testing.T) {
	for _, quota := range []config.SparkQuota{{CPU: 0, MemoryGiB: 4}, {CPU: 257, MemoryGiB: 4}, {CPU: 2, MemoryGiB: 1}, {CPU: 2, MemoryGiB: 1025}} {
		cfg := sparkFixture(t)
		cfg.Spec.Spark = &config.SparkConfig{Quota: quota}
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid spark quota rendered: %+v", quota)
		}
	}
	cfg := sparkFixture(t)
	cfg.Spec.Spark = nil
	cfg.Spec.Components.Enabled = []string{"spark"}
	if _, err := Render(cfg); err == nil {
		t.Fatal("enabling spark without its quota must fail")
	}
}
