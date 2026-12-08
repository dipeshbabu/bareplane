package upgradeplan

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/bootstrapapply"
)

const nodesJSON = `{"apiVersion":"v1","kind":"List","items":[
{"metadata":{"name":"homelab-control-plane-1","labels":{"node-role.kubernetes.io/control-plane":""}},"status":{"nodeInfo":{"kubeletVersion":"v1.35.7"},"conditions":[{"type":"MemoryPressure","status":"False"},{"type":"Ready","status":"True"}]}},
{"metadata":{"name":"homelab-control-plane-2","labels":{"node-role.kubernetes.io/control-plane":""}},"status":{"nodeInfo":{"kubeletVersion":"v1.35.7"},"conditions":[{"type":"Ready","status":"True"}]}},
{"metadata":{"name":"homelab-control-plane-3","labels":{"node-role.kubernetes.io/control-plane":""}},"status":{"nodeInfo":{"kubeletVersion":"v1.35.7"},"conditions":[{"type":"Ready","status":"True"}]}},
{"metadata":{"name":"homelab-gpu-workers-1","labels":{}},"status":{"nodeInfo":{"kubeletVersion":"v1.35.7"},"conditions":[{"type":"Ready","status":"True"}]}},
{"metadata":{"name":"homelab-gpu-workers-2"},"status":{"nodeInfo":{"kubeletVersion":"v1.35.7"},"conditions":[{"type":"Ready","status":"True"}]}}]}`

const versionJSON = `{"clientVersion":{"gitVersion":"v1.35.7","platform":"linux/amd64"},"kustomizeVersion":"v5.7.1","serverVersion":{"gitVersion":"v1.35.7"}}`

type fakeKubectl struct {
	calls   [][]string
	envs    [][]string
	version string
	nodes   string
	fail    bool
}

func (f *fakeKubectl) reader() Reader {
	return Reader{
		LookPath: func(name string) (string, error) { return "/fixture/bin/" + name, nil },
		Environ: func() []string {
			return []string{"PATH=/usr/bin", "HOME=/home/operator", "KUBECONFIG=/home/operator/.kube/config", "KUBECTL_KUBERC=true", "LANG=C.UTF-8"}
		},
		Run: func(_ context.Context, binary string, args, env []string) ([]byte, error) {
			f.calls = append(f.calls, append([]string{binary}, args...))
			f.envs = append(f.envs, env)
			if f.fail {
				return nil, errors.New("connection refused")
			}
			if slices.Contains(args, "version") {
				return []byte(f.version), nil
			}
			return []byte(f.nodes), nil
		},
	}
}

func writeProject(t *testing.T, completed int) string {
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
	for _, directory := range []string{filepath.Join(dir, ".bareplane"), filepath.Join(dir, ".bareplane", "state"), state} {
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	digest := strings.Repeat("ab", 32)
	data, err := json.MarshalIndent(bootstrapapply.Progress{Version: 1, Cluster: "homelab", Contract: digest, Trust: digest, Completed: completed}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, bootstrapapply.ProgressFilename), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, KubeconfigFilename), []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestInspectPlansMinorUpgradeFromLiveCluster(t *testing.T) {
	configPath := writeProject(t, 8)
	fake := &fakeKubectl{version: versionJSON, nodes: nodesJSON}
	plan, err := Inspect(context.Background(), configPath, fake.reader())
	if err != nil {
		t.Fatal(err)
	}
	if plan.Kind != KindMinor || plan.Current != "1.35.7" || plan.Target != "1.36.4" || len(plan.Steps) != 9 {
		t.Fatalf("unexpected plan %+v", plan)
	}
	kubeconfig := filepath.Join(filepath.Dir(configPath), ".bareplane", "state", "bootstrap", "admin.conf")
	for i, call := range fake.calls {
		if call[0] != "/fixture/bin/kubectl" || call[1] != "--kubeconfig" || call[2] != kubeconfig {
			t.Fatalf("call %d does not pin the private kubeconfig: %v", i, call)
		}
		verbs := strings.Join(call[6:], " ")
		if verbs != "version --output=json" && verbs != "get nodes --output=json" {
			t.Fatalf("call %d is not an allowed read: %v", i, call)
		}
		for _, entry := range fake.envs[i] {
			if strings.HasPrefix(entry, "KUBECONFIG=") || entry == "HOME=/home/operator" || entry == "KUBECTL_KUBERC=true" {
				t.Fatalf("call %d leaked operator kubectl environment %q", i, entry)
			}
		}
		if !slices.Contains(fake.envs[i], "KUBECTL_KUBERC=false") || !slices.Contains(fake.envs[i], "PATH=/usr/bin") {
			t.Fatalf("call %d environment is not isolated: %v", i, fake.envs[i])
		}
	}
	if len(fake.calls) != 2 {
		t.Fatalf("expected two read-only kubectl calls, got %v", fake.calls)
	}
}

func TestInspectRefusesWithoutCompleteOwnedState(t *testing.T) {
	incomplete := writeProject(t, 5)
	fake := &fakeKubectl{version: versionJSON, nodes: nodesJSON}
	if _, err := Inspect(context.Background(), incomplete, fake.reader()); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("incomplete bootstrap was not refused: %v", err)
	}

	untracked := writeProject(t, 8)
	if err := os.Remove(filepath.Join(filepath.Dir(untracked), ".bareplane", "state", "bootstrap", bootstrapapply.ProgressFilename)); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(context.Background(), untracked, fake.reader()); err == nil || !strings.Contains(err.Error(), "never adopted") {
		t.Fatalf("untracked cluster was not refused: %v", err)
	}

	missingCredential := writeProject(t, 8)
	if err := os.Remove(filepath.Join(filepath.Dir(missingCredential), ".bareplane", "state", "bootstrap", KubeconfigFilename)); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(context.Background(), missingCredential, fake.reader()); err == nil || !strings.Contains(err.Error(), "recover-kubeconfig") {
		t.Fatalf("missing kubeconfig was not refused: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("kubectl ran before local ownership checks passed: %v", fake.calls)
	}
}

func TestReadRefusesUnavailableOrMalformedResponses(t *testing.T) {
	for name, fake := range map[string]*fakeKubectl{
		"unreachable":     {fail: true},
		"no server":       {version: `{"clientVersion":{"gitVersion":"v1.35.7"}}`, nodes: nodesJSON},
		"trailing data":   {version: versionJSON + "{}", nodes: nodesJSON},
		"malformed nodes": {version: versionJSON, nodes: `{"kind":"Node"}`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := fake.reader().Read(context.Background(), "/private/admin.conf"); err == nil {
				t.Fatal("malformed or unavailable response was accepted")
			}
		})
	}
}

func TestRunBoundedRejectsOversizedOutput(t *testing.T) {
	var buffer boundedBuffer
	if _, err := buffer.Write(make([]byte, maximumOutput+1)); err == nil || !buffer.exceeded {
		t.Fatal("oversized kubectl output was accepted")
	}
}
