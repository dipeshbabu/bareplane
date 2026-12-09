package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func dataProfileFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/data-profile-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The profile is only as trustworthy as the component drills: it must render
// byte-identical payloads to every per-component fixture CI verified.
func TestDataProfileRendersExactlyTheVerifiedComponentPayloads(t *testing.T) {
	files, err := Render(dataProfileFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	var applications []string
	compared := 0
	for name, expected := range files {
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		switch {
		case strings.HasPrefix(name, "examples/gitops/data-root/"):
			if os.Getenv("BAREPLANE_UPDATE_DATA_FIXTURE") == "1" {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, expected, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(name, "examples/gitops/data-root/applications/") {
				applications = append(applications, strings.TrimSuffix(filepath.Base(name), ".yaml"))
			}
		case strings.HasPrefix(name, "components/"):
			compared++
		default:
			continue
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("data profile payload differs from its verified component fixture; explicitly regenerate", name, err)
		}
	}
	sort.Strings(applications)
	want := []string{"airflow", "argocd", "cert-manager", "kafka", "postgres", "spark", "storage", "trino"}
	if strings.Join(applications, ",") != strings.Join(want, ",") {
		t.Fatalf("data profile resolved %v, want %v", applications, want)
	}
	if compared < 20 {
		t.Fatalf("too few component payload files compared: %d", compared)
	}
}

func TestDataProfileRefusesMissingComponentContracts(t *testing.T) {
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) { c.Spec.Kafka = nil },
		func(c *config.Config) { c.Spec.Trino = nil },
		func(c *config.Config) { c.Spec.Spark = nil },
		func(c *config.Config) { c.Spec.Airflow = nil },
		func(c *config.Config) { c.Spec.Postgres = nil },
		func(c *config.Config) { c.Spec.Storage = nil },
		func(c *config.Config) { c.Spec.Components.Disabled = append(c.Spec.Components.Disabled, "kafka") },
	} {
		cfg := dataProfileFixture(t)
		mutate(&cfg)
		if _, err := Render(cfg); err == nil {
			t.Fatal("data profile rendered without a required component contract")
		}
	}
}
