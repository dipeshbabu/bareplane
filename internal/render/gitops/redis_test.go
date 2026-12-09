package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func redisFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/redis-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedRedisFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(redisFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/redis/") && !strings.HasPrefix(name, "examples/gitops/redis-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_REDIS_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("redis fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 6 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestRedisPersistsRetainsAndReferencesOnlySecretNames(t *testing.T) {
	files, err := Render(redisFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/redis/resources.yaml"])
	for _, expected := range []string{
		"image: " + ValkeyImage, "appendonly yes", "appendfsync everysec", "include /etc/valkey/auth/auth.conf",
		"secretName: valkey-auth", "key: auth.conf", "whenDeleted: Retain", "whenScaled: Retain", "storageClassName: lab-dynamic-csi",
		"storage: 1Gi", "readOnlyRootFilesystem: true", "pod-security.kubernetes.io/enforce: restricted", "bareplane.io/redis-client: \"true\"",
		"kind: NetworkPolicy", "maxmemory-policy noeviction",
		"volumeMode: Filesystem",
	} {
		if !strings.Contains(payload, expected) {
			t.Fatalf("redis payload lacks %q", expected)
		}
	}
	if !strings.Contains(string(files["examples/gitops/redis-root/applications/redis.yaml"]), "argocd.argoproj.io/compare-options: ServerSideDiff=true") {
		t.Fatal("redis Application must diff server-side so claim-template defaults are not drift")
	}
	if strings.Contains(payload, "requirepass") || strings.Contains(payload, "\nkind: Secret") {
		t.Fatal("redis payload must not carry a password or declare Secrets")
	}
}

func TestRedisRequiresProvisioningClassAndSecret(t *testing.T) {
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) {
			c.Spec.Storage = &config.StorageConfig{Strategy: "local-static", Volumes: []config.LocalVolume{{Name: "first", Node: "lab-control-1", CapacityGiB: 1}}}
		},
		func(c *config.Config) { c.Spec.Redis = &config.RedisConfig{StorageGiB: 0, AuthSecret: "valkey-auth"} },
		func(c *config.Config) { c.Spec.Redis = &config.RedisConfig{StorageGiB: 1} },
		func(c *config.Config) { c.Spec.Redis = nil; c.Spec.Components.Enabled = []string{"redis"} },
	} {
		cfg := redisFixture(t)
		mutate(&cfg)
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid redis contract rendered: %+v", cfg.Spec.Redis)
		}
	}
}
