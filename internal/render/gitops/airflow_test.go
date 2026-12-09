package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func airflowFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/airflow-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedAirflowFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(airflowFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/airflow/") && !strings.HasPrefix(name, "examples/gitops/airflow-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_AIRFLOW_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("airflow fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 8 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestAirflowPayloadIsPinnedIsolatedAndReferencesOnlySecretNames(t *testing.T) {
	files, err := Render(airflowFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/airflow/resources.yaml"])
	for _, expected := range []string{
		"image: " + AirflowImage, "AIRFLOW__CORE__EXECUTOR", "LocalExecutor", "FabAuthManager",
		"http://bareplane-airflow-api.data-airflow.svc:8080/execution/", "name: airflow-runtime",
		"key: connection", "key: fernet-key", "key: jwt-secret", "key: api-secret-key", "key: admin-password",
		"argocd.argoproj.io/hook: Sync", "airflow db migrate", "airflow fab-db migrate", "kind: NetworkPolicy",
		"bareplane.io/airflow-client: \"true\"", "pod-security.kubernetes.io/enforce: restricted", "optional: true",
		"name: bareplane-airflow-scheduler", "value: /opt/airflow/dag-source/..data", "name: bareplane-airflow-dag-processor", "name: bareplane-airflow-triggerer",
	} {
		if !strings.Contains(payload, expected) {
			t.Fatalf("airflow payload lacks %q", expected)
		}
	}
	if strings.Contains(payload, "\nkind: Secret") || strings.Contains(payload, "LOAD_EXAMPLES\n          value: \"True\"") {
		t.Fatal("airflow payload must not declare Secrets or load examples")
	}
}

func TestAirflowRequiresPostgresAndRuntimeSecret(t *testing.T) {
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) { c.Spec.Postgres = nil },
		func(c *config.Config) { c.Spec.Airflow = &config.AirflowConfig{} },
		func(c *config.Config) { c.Spec.Airflow = nil; c.Spec.Components.Enabled = []string{"airflow"} },
	} {
		cfg := airflowFixture(t)
		mutate(&cfg)
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid airflow contract rendered: %+v", cfg.Spec.Airflow)
		}
	}
}
