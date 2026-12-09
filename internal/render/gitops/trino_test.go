package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func trinoFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/trino-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedTrinoFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(trinoFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/trino/") && !strings.HasPrefix(name, "examples/gitops/trino-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_TRINO_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("trino fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 8 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestTrinoPayloadIsPinnedIsolatedAndReferencesOnlySecretNames(t *testing.T) {
	files, err := Render(trinoFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/trino/resources.yaml"])
	for _, expected := range []string{
		"image: " + TrinoImage, "connector.name=postgresql", "connector.name=tpch",
		"jdbc:postgresql://bareplane-postgres-rw.data-postgres.svc:5432/app", "connection-password=${ENV:POSTGRES_PASSWORD}",
		"name: trino-postgres", "key: password", "node-scheduler.include-coordinator=false",
		"discovery.uri=http://bareplane-trino.data-trino.svc:8080", "bareplane.io/trino-client: \"true\"",
		"kind: NetworkPolicy", "runAsNonRoot: true", "/usr/lib/trino/bin/health-check", "pod-security.kubernetes.io/enforce: restricted", "name: bareplane-trino-worker",
	} {
		if !strings.Contains(payload, expected) {
			t.Fatalf("trino payload lacks %q", expected)
		}
	}
	if strings.Contains(payload, "kind: Secret") || strings.Contains(payload, "\nkind: Secret") {
		t.Fatal("trino payload must not declare Secrets")
	}
	if !strings.Contains(string(files["examples/gitops/trino-root/applications/trino.yaml"]), "namespace: data-trino") {
		t.Fatal("trino Application must target its namespace")
	}
}

func TestTrinoWithoutWorkersSchedulesOnTheCoordinator(t *testing.T) {
	cfg := trinoFixture(t)
	cfg.Spec.Trino = &config.TrinoConfig{Workers: 0, PostgresCredentialsSecret: "trino-postgres"}
	files, err := Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/trino/resources.yaml"])
	if !strings.Contains(payload, "node-scheduler.include-coordinator=true") || strings.Count(payload, "kind: Deployment") != 1 {
		t.Fatal("a coordinator-only Trino must schedule work on the coordinator and render no workers")
	}
}

func TestTrinoRequiresPostgresAndBounds(t *testing.T) {
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) { c.Spec.Postgres = nil },
		func(c *config.Config) {
			c.Spec.Trino = &config.TrinoConfig{Workers: 9, PostgresCredentialsSecret: "trino-postgres"}
		},
		func(c *config.Config) {
			c.Spec.Trino = &config.TrinoConfig{Workers: -1, PostgresCredentialsSecret: "trino-postgres"}
		},
		func(c *config.Config) { c.Spec.Trino = &config.TrinoConfig{Workers: 1} },
		func(c *config.Config) { c.Spec.Trino = nil; c.Spec.Components.Enabled = []string{"trino"} },
	} {
		cfg := trinoFixture(t)
		mutate(&cfg)
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid trino contract rendered: %+v", cfg.Spec.Trino)
		}
	}
}
