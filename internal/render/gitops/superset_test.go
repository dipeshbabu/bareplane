package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func supersetFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/superset-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedSupersetFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(supersetFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/superset/") && !strings.HasPrefix(name, "examples/gitops/superset-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_SUPERSET_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("superset fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 9 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestSupersetUsesThePinnedImageAndOnlySecretReferences(t *testing.T) {
	cfg := supersetFixture(t)
	files, err := Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/superset/resources.yaml"])
	for _, expected := range []string{
		"image: " + cfg.Spec.Superset.Image, "name: superset-runtime", "key: secret-key", "key: database-uri", "key: admin-password",
		`SECRET_KEY = os.environ["SUPERSET_SECRET_KEY"]`, "superset db upgrade", "superset init", "argocd.argoproj.io/hook: Sync",
		"bareplane.io/trino-client: \"true\"", "bareplane.io/superset-client: \"true\"", "pod-security.kubernetes.io/enforce: restricted",
		"kind: NetworkPolicy", "/app/pythonpath/superset_config.py",
	} {
		if !strings.Contains(payload, expected) {
			t.Fatalf("superset payload lacks %q", expected)
		}
	}
	if strings.Contains(payload, "\nkind: Secret") {
		t.Fatal("superset payload must not declare Secrets")
	}
	dockerfile, err := os.ReadFile("../../../images/superset/Dockerfile")
	if err != nil || !strings.Contains(string(dockerfile), "apache/superset:"+SupersetVersion+"@sha256:") || !strings.Contains(string(dockerfile), "--require-hashes") {
		t.Fatal("the Superset image recipe must pin its base by digest and install hash-checked drivers", err)
	}
}

func TestSupersetRequiresDigestPinnedImageAndDependencies(t *testing.T) {
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) {
			c.Spec.Superset = &config.SupersetConfig{Image: "apache/superset:6.1.0", RuntimeSecret: "superset-runtime"}
		},
		func(c *config.Config) {
			c.Spec.Superset = &config.SupersetConfig{Image: c.Spec.Superset.Image}
		},
		func(c *config.Config) { c.Spec.Trino = nil },
		func(c *config.Config) { c.Spec.Superset = nil; c.Spec.Components.Enabled = []string{"superset"} },
	} {
		cfg := supersetFixture(t)
		mutate(&cfg)
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid superset contract rendered: %+v", cfg.Spec.Superset)
		}
	}
}
