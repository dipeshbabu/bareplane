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

func kafkaFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/kafka-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedKafkaFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(kafkaFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/kafka/") && !strings.HasPrefix(name, "examples/gitops/kafka-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_KAFKA_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("kafka fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 8 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestKafkaPayloadIsPinnedRetainedAndTLSOnly(t *testing.T) {
	data, err := assets.ReadFile("assets/kafka/operator.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))); got != "1d5625a19e4170367227ac6466cdfbf904d32807f0d3bc7de8b119471fa39732" {
		t.Fatalf("kafka operator payload is not the reviewed curation: %s", got)
	}
	files, err := Render(kafkaFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"components/kafka/operator.yaml", "components/kafka/cluster.yaml"} {
		decoder := yaml.NewDecoder(bytes.NewReader(files[name]))
		for {
			var obj map[string]any
			if err := decoder.Decode(&obj); err != nil {
				break
			}
			annotations, _ := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
			if annotations["bareplane.io/cluster"] != "lab" || annotations["bareplane.io/component"] != "kafka" {
				t.Fatalf("%s %v lacks ownership annotations", name, obj["kind"])
			}
		}
		for _, line := range strings.Split(string(files[name]), "\n") {
			if strings.Contains(line, "quay.io/strimzi/") && !strings.Contains(line, "@sha256:") {
				t.Fatalf("%s contains an unpinned image: %s", name, line)
			}
		}
	}
	operator := string(files["components/kafka/operator.yaml"])
	// The operator validates an image for every supported version at startup,
	// so every mapping must be present and digest pinned.
	for _, version := range []string{"4.2.0", "4.2.1", "4.2.2", "4.3.0", "4.3.1", "4.3.2"} {
		if !strings.Contains(operator, version+"=quay.io/strimzi/kafka:1.3.1-kafka-"+version+"@sha256:") {
			t.Fatalf("operator lacks a pinned image for supported Kafka %s", version)
		}
	}
	if !strings.Contains(operator, "STRIMZI_POD_SECURITY_PROVIDER_CLASS") {
		t.Fatal("operator must build operands under the restricted provider")
	}
	cluster := string(files["components/kafka/cluster.yaml"])
	for _, expected := range []string{
		"deleteClaim: false", "class: lab-dynamic-csi", "size: 1Gi", "type: persistent-claim", "kraftMetadata: shared",
		"version: " + KafkaVersion, "tls: true", "port: 9093", "auto.create.topics.enable: false",
		"default.replication.factor: 1", "min.insync.replicas: 1", "- controller", "- broker",
	} {
		if !strings.Contains(cluster, expected) {
			t.Fatalf("kafka cluster payload lacks %q", expected)
		}
	}
	if strings.Contains(cluster, "tls: false") || strings.Contains(cluster, "type: ephemeral") {
		t.Fatal("kafka must not expose plaintext listeners or ephemeral storage")
	}
}

func TestKafkaReplicationFollowsNodeCount(t *testing.T) {
	cfg := kafkaFixture(t)
	cfg.Spec.Kafka = &config.KafkaConfig{Replicas: 3, StorageGiB: 10}
	files, err := Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cluster := string(files["components/kafka/cluster.yaml"])
	for _, expected := range []string{"replicas: 3", "default.replication.factor: 3", "min.insync.replicas: 2", "transaction.state.log.min.isr: 2", "size: 10Gi"} {
		if !strings.Contains(cluster, expected) {
			t.Fatalf("three-node kafka lacks %q", expected)
		}
	}
}

func TestKafkaRequiresProvisioningClassAndBounds(t *testing.T) {
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) {
			c.Spec.Storage = &config.StorageConfig{Strategy: "local-static", Volumes: []config.LocalVolume{{Name: "first", Node: "lab-control-1", CapacityGiB: 1}}}
		},
		func(c *config.Config) { c.Spec.Kafka = &config.KafkaConfig{Replicas: 0, StorageGiB: 1} },
		func(c *config.Config) { c.Spec.Kafka = &config.KafkaConfig{Replicas: 4, StorageGiB: 1} },
		func(c *config.Config) { c.Spec.Kafka = &config.KafkaConfig{Replicas: 1, StorageGiB: 0} },
		func(c *config.Config) { c.Spec.Kafka = nil; c.Spec.Components.Enabled = []string{"kafka"} },
	} {
		cfg := kafkaFixture(t)
		mutate(&cfg)
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid kafka contract rendered: %+v", cfg.Spec.Kafka)
		}
	}
}
