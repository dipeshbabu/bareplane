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
)

func flinkFixture(t *testing.T) config.Config {
	t.Helper()
	data, err := os.ReadFile("../../../examples/flink-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPublishedFlinkFixtureMatchesRenderer(t *testing.T) {
	files, err := Render(flinkFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for name, expected := range files {
		if !strings.HasPrefix(name, "components/flink/") && !strings.HasPrefix(name, "examples/gitops/flink-root/") {
			continue
		}
		count++
		path := filepath.Join("..", "..", "..", filepath.FromSlash(name))
		if os.Getenv("BAREPLANE_UPDATE_FLINK_FIXTURE") == "1" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, expected, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(actual, []byte("\r\n"), []byte("\n")), expected) {
			t.Fatal("flink fixture differs; explicitly regenerate", name, err)
		}
	}
	if count != 7 {
		t.Fatalf("unexpected fixture file count: %d", count)
	}
}

func TestFlinkOperatorIsTheReviewedRenderWithClusterStateDefaults(t *testing.T) {
	data, err := assets.ReadFile("assets/flink/operator.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))); got != "31e0e2482f957bce0eea05047402a75876b1078ade18c0c1f121d7320cef3102" {
		t.Fatalf("flink operator payload is not the reviewed chart render: %s", got)
	}
	files, err := Render(flinkFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	operator := string(files["components/flink/operator.yaml"])
	for _, expected := range []string{
		"state.checkpoints.dir: s3://bareplane-ci/lab/flink/checkpoints", "state.savepoints.dir: s3://bareplane-ci/lab/flink/savepoints",
		"s3.endpoint: https://192.0.2.1:9443", "s3.path.style.access: true", "fs.s3a.endpoint.region: us-east-1", "kubernetes.operator.savepoint.format.type: NATIVE", "kubernetes.operator.watched.namespaces: data-flink",
		"@sha256:ccdd39d45fc4ffa97de08075302973aa2016bc2f4c9e65ad0b764a12555a4dfe", "runAsNonRoot: true",
	} {
		if !strings.Contains(operator, expected) {
			t.Fatalf("flink operator payload lacks %q", expected)
		}
	}
	for _, forbidden := range []string{"kind: MutatingWebhookConfiguration", "kind: ValidatingWebhookConfiguration", "kind: ClusterRole\n", "\nkind: Secret"} {
		if strings.Contains(operator, forbidden) {
			t.Fatalf("flink operator payload must not contain %q", forbidden)
		}
	}
	// CRD schemas describe hostPath fields; only the Deployment must not use one.
	for _, document := range strings.Split(operator, "\n---\n") {
		if strings.Contains(document, "kind: Deployment") && strings.Contains(document, "hostPath:") {
			t.Fatal("the Flink operator must not mount host paths")
		}
	}
	if !strings.Contains(string(files["examples/gitops/flink-root/applications/flink.yaml"]), "argocd.argoproj.io/compare-options: ServerSideDiff=true") {
		t.Fatal("the Flink Application must diff server-side so generated CRD defaults are not drift")
	}
	if !strings.Contains(string(files["components/flink/namespace.yaml"]), "pod-security.kubernetes.io/enforce: restricted") {
		t.Fatal("flink namespace must enforce the restricted Pod Security level")
	}
	example, err := os.ReadFile("../../../examples/flink-checkpointed-job.yaml")
	if err != nil || !strings.Contains(string(example), FlinkImage) || !strings.Contains(string(example), "flink-s3-fs-hadoop-"+FlinkVersion+".jar") {
		t.Fatal("the documented Flink job must use the pinned runtime and its matching S3 plugin", err)
	}
}

func TestFlinkRequiresTheCheckpointContract(t *testing.T) {
	for _, mutate := range []func(*config.FlinkCheckpoints){
		func(c *config.FlinkCheckpoints) { c.EndpointURL = "http://192.0.2.1:9000" },
		func(c *config.FlinkCheckpoints) { c.Bucket = "Bad_Bucket" },
		func(c *config.FlinkCheckpoints) { c.CredentialsSecret = "" },
		func(c *config.FlinkCheckpoints) { c.CASecret = &config.SecretKeyReference{Name: "ca"} },
	} {
		cfg := flinkFixture(t)
		settings := *cfg.Spec.Flink
		mutate(&settings.Checkpoints)
		cfg.Spec.Flink = &settings
		if _, err := Render(cfg); err == nil {
			t.Fatalf("invalid flink contract rendered: %+v", settings)
		}
	}
}
