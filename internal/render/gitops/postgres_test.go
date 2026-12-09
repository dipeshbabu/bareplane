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

func postgresFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/postgres-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedPostgresFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(postgresFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/postgres/") && !strings.HasPrefix(name, "examples/gitops/postgres-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_POSTGRES_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("postgres fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 10 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestPostgresPayloadIsPinnedAndReferencesOnlySecretNames(t *testing.T) {
	files, err := Render(postgresFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, digest := range map[string]string{
		"assets/postgres/operator.yaml": "4318659bebeecea368ca6a4ecb23c2579406444c8fa0783d25a965a33c477afc",
		"assets/postgres/plugin.yaml":   "66e9c691659dde25708ba3d9ca32e1ef31a14e9aae5fbb45941d8ea715e13550",
	} {
		data, err := assets.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))); got != digest {
			t.Fatalf("%s is not the reviewed curated payload: %s", name, got)
		}
	}
	for _, name := range []string{"components/postgres/operator.yaml", "components/postgres/plugin.yaml", "components/postgres/cluster.yaml"} {
		decoder := yaml.NewDecoder(bytes.NewReader(files[name]))
		for {
			var obj map[string]any
			if err := decoder.Decode(&obj); err != nil {
				break
			}
			annotations, _ := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
			if annotations["bareplane.io/cluster"] != "lab" || annotations["bareplane.io/component"] != "postgres" {
				t.Fatalf("%s %v lacks ownership annotations", name, obj["kind"])
			}
			if obj["kind"] == "Secret" && obj["metadata"].(map[string]any)["name"] != "plugin-barman-cloud-5kkd8f288d" {
				t.Fatal("postgres payload must not declare credential Secrets")
			}
		}
		for _, line := range strings.Split(string(files[name]), "\n") {
			field := strings.TrimPrefix(strings.TrimSpace(line), "- ")
			if (strings.HasPrefix(field, "image: ") || strings.HasPrefix(field, "imageName: ")) && !strings.Contains(line, "@sha256:") {
				t.Fatalf("%s contains an unpinned image: %s", name, line)
			}
		}
	}
	cluster := string(files["components/postgres/cluster.yaml"])
	for _, expected := range []string{
		"destinationPath: s3://bareplane-ci/lab/", "endpointURL: https://192.0.2.1:9443", "storageClass: lab-dynamic-csi",
		"name: postgres-backup-s3", "key: ACCESS_KEY_ID", "key: ACCESS_SECRET_KEY", "isWALArchiver: true", "retentionPolicy: 7d",
		"immediate: true", "method: plugin", "imageName: " + PostgresImage, "instances: 2", "size: 1Gi",
	} {
		if !strings.Contains(cluster, expected) {
			t.Fatalf("postgres cluster payload lacks %q", expected)
		}
	}
	app := string(files["examples/gitops/postgres-root/applications/postgres.yaml"])
	if !strings.Contains(app, "cnpg-mutating-webhook-configuration") || !strings.Contains(app, "RespectIgnoreDifferences=true") || !strings.Contains(app, "namespace: cnpg-system") ||
		!strings.Contains(app, "argocd.argoproj.io/compare-options: ServerSideDiff=true,IncludeMutationWebhook=true") {
		t.Fatal("postgres Application must diff through the webhook and ignore only operator-injected CA bundles")
	}
}

func TestPostgresRequiresProvisioningClassAndBackupContract(t *testing.T) {
	cfg := postgresFixture(t)
	cfg.Spec.Storage = &config.StorageConfig{Strategy: "local-static", Volumes: []config.LocalVolume{{Name: "first", Node: "lab-control-1", CapacityGiB: 1}}}
	if _, err := Render(cfg); err == nil || !strings.Contains(err.Error(), "existing-class") {
		t.Fatalf("static local volumes must not back CloudNativePG claims: %v", err)
	}
	for _, mutate := range []func(*config.PostgresConfig){
		func(p *config.PostgresConfig) { p.Backup.EndpointURL = "http://192.0.2.1:9000" },
		func(p *config.PostgresConfig) { p.Backup.EndpointURL = "https://user:secret@s3.example.com" },
		func(p *config.PostgresConfig) { p.Backup.Bucket = "Bad_Bucket" },
		func(p *config.PostgresConfig) { p.Backup.Bucket = "192.168.0.1" },
		func(p *config.PostgresConfig) { p.Backup.CredentialsSecret = "" },
		func(p *config.PostgresConfig) { p.Backup.CASecret = &config.SecretKeyReference{Name: "ca"} },
		func(p *config.PostgresConfig) { p.Backup.RetentionDays = 0 },
		func(p *config.PostgresConfig) { p.Instances = 4 },
		func(p *config.PostgresConfig) { p.StorageGiB = 0 },
	} {
		cfg := postgresFixture(t)
		settings := *cfg.Spec.Postgres
		mutate(&settings)
		cfg.Spec.Postgres = &settings
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid postgres contract rendered: %+v", settings)
		}
	}
	cfg = postgresFixture(t)
	cfg.Spec.Postgres = nil
	cfg.Spec.Components.Enabled = []string{"postgres"}
	if _, err := Render(cfg); err == nil || !strings.Contains(err.Error(), "spec.postgres") {
		t.Fatalf("enabling postgres without its backup contract must fail: %v", err)
	}
}

func TestDataProfileRequiresEveryComponentContract(t *testing.T) {
	cfg := postgresFixture(t)
	cfg.Spec.Profiles = []string{"data"}
	// Postgres alone cannot satisfy the profile: Kafka, Trino, Spark and
	// Airflow each need their own explicit contract before rendering.
	if _, err := Render(cfg); err == nil {
		t.Fatal("data profile rendered without every component's contract")
	}
}
