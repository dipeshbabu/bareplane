package bootstrapapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
)

const (
	controlKey = "192.0.2.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIControl\n"
	workerKey  = "192.0.2.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIWorkerOld\n"
	rotatedKey = "192.0.2.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIWorkerNew\n"
)

func workerFixture(t *testing.T) fixture {
	t.Helper()
	f := newFixture(t)
	f.rewrite(t, func() {
		f.cfg.Spec.Nodes = append(f.cfg.Spec.Nodes, config.NodeGroup{Name: "worker", Role: "worker", Count: 1, CPU: 2, MemoryGB: 3, DiskGB: 24})
		f.cfg.Spec.Bootstrap.SSH.Hosts = map[string]string{"lab-control-1": "192.0.2.11", "lab-worker-1": "192.0.2.12"}
	})
	if err := os.WriteFile(f.trust, []byte("# managed\n"+controlKey+workerKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatal(err)
	}
	return f
}

type call struct{ phase, limit, playbook string }

func recordingRunner(t *testing.T, calls *[]call, fail *bool) Runner {
	return func(_ context.Context, request Request) error {
		args, err := phaseArguments(request)
		if err != nil {
			t.Fatalf("unsafe replacement request %+v: %v", request, err)
		}
		*calls = append(*calls, call{request.Phase, request.Limit, args[len(args)-1]})
		if fail != nil && *fail {
			return errors.New("interrupted")
		}
		return nil
	}
}

func TestWorkerReplacementRetiresThenRejoinsWithRotatedTrust(t *testing.T) {
	f := workerFixture(t)
	before, _, _ := ReadProgress(f.path)
	stateDir := filepath.Dir(f.trust)
	receipt := filepath.Join(stateDir, "kubelet-tls-lab-worker-1-"+strings.Repeat("ab", 32)+".json")
	other := filepath.Join(stateDir, "kubelet-tls-lab-control-1-"+strings.Repeat("ab", 32)+".json")
	for _, path := range []string{receipt, other} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var calls []call
	replace := f.options
	replace.ReplaceWorker = "lab-worker-1"
	replace.Runner = recordingRunner(t, &calls, nil)
	if err := Apply(context.Background(), replace); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []call{{"health", "", "worker_retire.yaml"}}) {
		t.Fatalf("retire ran %v", calls)
	}
	record, pending, err := ReadWorkerReplacement(f.path)
	if err != nil || !pending || record.Node != "lab-worker-1" || record.Trust != before.Trust || !strings.Contains(record.KnownHosts, workerKey) {
		t.Fatalf("retirement not recorded: %+v %v %v", record, pending, err)
	}
	if _, err := os.Stat(receipt); !os.IsNotExist(err) {
		t.Fatal("the retired worker's serving-TLS receipt was not archived")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("another node's serving-TLS receipt was moved")
	}

	normal := f.options
	normal.Runner = func(context.Context, Request) error { t.Fatal("ordinary apply ran during a replacement"); return nil }
	if err := Apply(context.Background(), normal); err == nil || !strings.Contains(err.Error(), "being replaced") {
		t.Fatalf("ordinary apply accepted a pending replacement: %v", err)
	}

	if err := os.WriteFile(f.trust, []byte("# managed\n"+controlKey+rotatedKey), 0o600); err != nil {
		t.Fatal(err)
	}
	calls = nil
	fail := true
	replace.Runner = recordingRunner(t, &calls, &fail)
	if err := Apply(context.Background(), replace); err == nil {
		t.Fatal("interrupted rejoin accepted")
	}
	if progress, _, _ := ReadProgress(f.path); progress.Trust != before.Trust || progress.Completed != len(phases) {
		t.Fatalf("an interrupted rejoin rebound progress: %+v", progress)
	}
	if _, pending, _ := ReadWorkerReplacement(f.path); !pending {
		t.Fatal("an interrupted rejoin dropped the replacement record")
	}

	calls = nil
	fail = false
	if err := Apply(context.Background(), replace); err != nil {
		t.Fatal(err)
	}
	want := []call{
		{"host_prepare", "lab-worker-1", "host_prepare.yaml"},
		{"kubernetes_install", "lab-worker-1", "kubernetes_install.yaml"},
		{"join", "lab-control-1,lab-worker-1", "join.yaml"},
		{"health", "", "health.yaml"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("rejoin ran %v, want %v", calls, want)
	}
	after, _, err := ReadProgress(f.path)
	if err != nil || after.Trust == before.Trust || after.Contract != before.Contract || after.Completed != len(phases) || after.Active != "" {
		t.Fatalf("progress not rebound to rotated trust: %+v %v", after, err)
	}
	if _, pending, _ := ReadWorkerReplacement(f.path); pending {
		t.Fatal("replacement record remained after the rejoin")
	}
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatalf("ordinary health rerun failed after replacement: %v", err)
	}
}

func TestWorkerReplacementRefusesUnsafeRequests(t *testing.T) {
	f := workerFixture(t)
	never := func(context.Context, Request) error { t.Fatal("unsafe replacement executed"); return nil }
	for node, want := range map[string]string{"lab-control-1": "use the control-plane replacement", "lab-worker-9": "not a configured machine"} {
		options := f.options
		options.ReplaceWorker = node
		options.Runner = never
		if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", node, err)
		}
	}
	options := f.options
	options.ReplaceWorker = "lab-worker-1"
	options.CiliumUpgrade = true
	options.Runner = never
	if err := Apply(context.Background(), options); err == nil {
		t.Fatal("mixed maintenance accepted")
	}

	options = f.options
	options.ReplaceWorker = "lab-worker-1"
	options.Runner = func(context.Context, Request) error { return nil }
	if err := Apply(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	// Rotating a control plane's key too must not ride along with the worker.
	if err := os.WriteFile(f.trust, []byte("# managed\n192.0.2.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOther\n"+rotatedKey), 0o600); err != nil {
		t.Fatal(err)
	}
	options.Runner = never
	if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), "other than the replaced worker") {
		t.Fatalf("unrelated trust rotation accepted: %v", err)
	}
	other := f.options
	other.ReplaceWorker = "lab-worker-2"
	other.Runner = never
	if err := Apply(context.Background(), other); err == nil {
		t.Fatal("a second replacement started while one was pending")
	}
}

func TestReplacementRunnerRejectsUnsafeLimits(t *testing.T) {
	for _, request := range []Request{
		{Phase: "join", ReplaceWorker: "lab-worker-1", ReplaceStage: "join", Limit: "all"},
		{Phase: "join", ReplaceWorker: "lab-worker-1", ReplaceStage: "join", Limit: "lab-worker-1,lab-control-1"},
		{Phase: "host_prepare", ReplaceWorker: "lab-worker-1", ReplaceStage: "join"},
		{Phase: "control_plane_init", ReplaceWorker: "lab-worker-1", ReplaceStage: "join", Limit: "lab-worker-1"},
		{Phase: "health", ReplaceWorker: "lab-worker-1", ReplaceStage: "join", Limit: "lab-worker-1"},
		{Phase: "health", ReplaceWorker: "lab-worker-1", ReplaceStage: "retire", KubeletServingTLS: true},
		{Phase: "join", Limit: "lab-worker-1"},
	} {
		if _, err := phaseArguments(request); err == nil {
			t.Fatalf("unsafe request accepted: %+v", request)
		}
	}
}

func TestTrustChangedOnlyFor(t *testing.T) {
	old := []byte("# a\n" + controlKey + workerKey)
	if !trustChangedOnlyFor(old, []byte("# b\n"+controlKey+rotatedKey), "192.0.2.12") {
		t.Fatal("a worker-only rotation was refused")
	}
	if trustChangedOnlyFor(old, []byte("# b\n"+controlKey), "192.0.2.12") {
		t.Fatal("removing the worker's key entirely was accepted")
	}
	if trustChangedOnlyFor(old, []byte("# b\n"+rotatedKey), "192.0.2.12") {
		t.Fatal("dropping another machine's key was accepted")
	}
	if trustChangedOnlyFor(old, []byte("# b\n"+controlKey+rotatedKey), "192.0.2.1") {
		t.Fatal("a host-name prefix matched a different machine")
	}
}
