package gitops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func clickhouseFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/clickhouse-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedClickHouseFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(clickhouseFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/clickhouse/") && !strings.HasPrefix(name, "examples/gitops/clickhouse-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_CLICKHOUSE_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("clickhouse fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 6 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestClickHouseBacksUpOffHostWithoutCredentialsInGitOrQueries(t *testing.T) {
	files, err := Render(clickhouseFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	payload := string(files["components/clickhouse/resources.yaml"])
	for _, expected := range []string{
		"image: " + ClickHouseImage, "<type>s3_plain</type>", "<endpoint>https://192.0.2.1:9443/bareplane-ci/lab/clickhouse/</endpoint>",
		`from_env="BACKUP_ACCESS_KEY_ID"`, `from_env="BAREPLANE_CLICKHOUSE_PASSWORD"`, "<allowed_disk>backups_s3</allowed_disk>",
		"/etc/clickhouse-server/backup-ca/ca.crt", "kind: CronJob", "schedule: 0 2 * * *", "TO Disk('backups_s3', 'daily/$stamp')",
		"name: clickhouse-backup-s3", "name: clickhouse-auth", "whenDeleted: Retain", "readOnlyRootFilesystem: true",
		"pod-security.kubernetes.io/enforce: restricted", "kind: NetworkPolicy", "/usr/bin/clickhouse-server",
	} {
		if !strings.Contains(payload, expected) {
			t.Fatalf("clickhouse payload lacks %q", expected)
		}
	}
	if !strings.Contains(string(files["examples/gitops/clickhouse-root/applications/clickhouse.yaml"]), "argocd.argoproj.io/compare-options: ServerSideDiff=true") ||
		!strings.Contains(payload, "volumeMode: Filesystem") {
		t.Fatal("clickhouse StatefulSet must state claim-template defaults and diff server-side")
	}
	if strings.Contains(payload, "\nkind: Secret") || strings.Contains(payload, "S3('") {
		t.Fatal("clickhouse must not declare Secrets or put credentials into backup queries")
	}
}

func TestClickHouseRequiresProvisioningClassAndBackupContract(t *testing.T) {
	for _, mutate := range []func(*config.ClickHouseConfig){
		func(c *config.ClickHouseConfig) { c.StorageGiB = 0 },
		func(c *config.ClickHouseConfig) { c.AuthSecret = "" },
		func(c *config.ClickHouseConfig) { c.Backup.EndpointURL = "http://192.0.2.1:9000" },
		func(c *config.ClickHouseConfig) { c.Backup.Bucket = "No_Bucket" },
		func(c *config.ClickHouseConfig) { c.Backup.CredentialsSecret = "" },
	} {
		cfg := clickhouseFixture(t)
		settings := *cfg.Spec.ClickHouse
		mutate(&settings)
		cfg.Spec.ClickHouse = &settings
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid clickhouse contract rendered: %+v", settings)
		}
	}
	cfg := clickhouseFixture(t)
	cfg.Spec.Storage = &config.StorageConfig{Strategy: "local-static", Volumes: []config.LocalVolume{{Name: "first", Node: "lab-control-1", CapacityGiB: 1}}}
	if _, err := Render(cfg); err == nil {
		t.Fatal("clickhouse rendered on static local volumes")
	}
}
