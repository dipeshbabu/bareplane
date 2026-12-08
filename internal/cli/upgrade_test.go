package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/bootstrapapply"
	"github.com/dipeshbabu/bareplane/internal/upgradeplan"
)

func writeUpgradeProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	example, err := os.ReadFile(filepath.Join("..", "..", "examples", "bareplane.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "bareplane.yaml")
	if err := os.WriteFile(configPath, example, 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, ".bareplane", "state", "bootstrap")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("cd", 32)
	data, _ := json.MarshalIndent(bootstrapapply.Progress{Version: 1, Cluster: "homelab", Contract: digest, Trust: digest, Completed: 8}, "", "  ")
	if err := os.WriteFile(filepath.Join(state, bootstrapapply.ProgressFilename), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, upgradeplan.KubeconfigFilename), []byte("kind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func upgradeReader(server, kubelet string) upgradeplan.Reader {
	nodes := `{"kind":"List","items":[`
	for i, name := range []string{"homelab-control-plane-1", "homelab-control-plane-2", "homelab-control-plane-3", "homelab-gpu-workers-1", "homelab-gpu-workers-2"} {
		labels := `{}`
		if i < 3 {
			labels = `{"node-role.kubernetes.io/control-plane":""}`
		}
		if i > 0 {
			nodes += ","
		}
		nodes += `{"metadata":{"name":"` + name + `","labels":` + labels + `},"status":{"nodeInfo":{"kubeletVersion":"v` + kubelet + `"},"conditions":[{"type":"Ready","status":"True"}]}}`
	}
	nodes += "]}"
	return upgradeplan.Reader{
		LookPath: func(string) (string, error) { return "/fixture/kubectl", nil },
		Environ:  func() []string { return nil },
		Run: func(_ context.Context, _ string, args, _ []string) ([]byte, error) {
			if slices.Contains(args, "version") {
				return []byte(`{"clientVersion":{"gitVersion":"v` + server + `"},"serverVersion":{"gitVersion":"v` + server + `"}}`), nil
			}
			return []byte(nodes), nil
		},
	}
}

func TestRunUpgradePlanPrintsReadOnlySequence(t *testing.T) {
	configPath := writeUpgradeProject(t)
	var stdout, stderr bytes.Buffer
	if code := runUpgrade([]string{"plan", configPath}, &stdout, &stderr, upgradeReader("1.36.1", "1.36.1")); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	output := stdout.String()
	for _, want := range []string{"current: 1.36.1\n", "target: 1.36.4\n", "change: patch\n", "  1. take and verify an etcd snapshot", "do not re-run bootstrap apply to upgrade", "No changes were made."} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q:\n%s", want, output)
		}
	}
}

func TestRunUpgradePlanReportsNoChange(t *testing.T) {
	configPath := writeUpgradeProject(t)
	var stdout, stderr bytes.Buffer
	if code := runUpgrade([]string{"plan", configPath}, &stdout, &stderr, upgradeReader("1.36.4", "1.36.4")); code != 0 || !strings.Contains(stdout.String(), "change: none") || strings.Contains(stdout.String(), "sequence:") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestRunUpgradePlanListsRefusals(t *testing.T) {
	configPath := writeUpgradeProject(t)
	var stdout, stderr bytes.Buffer
	code := runUpgrade([]string{"plan", configPath}, &stdout, &stderr, upgradeReader("1.36.4", "1.36.3"))
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "upgrade plan: refused\n  - node homelab-control-plane-1 runs kubelet 1.36.3") || !strings.Contains(stderr.String(), "No changes were made.") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunUpgradeRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{{"apply"}, {"plan", "--force"}, {"plan", "a.yaml", "b.yaml"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(append([]string{"upgrade"}, args...), &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Fatalf("args %v returned %d: %s %s", args, code, stdout.String(), stderr.String())
		}
	}
}
