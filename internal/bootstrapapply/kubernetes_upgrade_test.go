package bootstrapapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func upgradeFixture(t *testing.T, from, to string) fixture {
	t.Helper()
	f := newFixture(t)
	f.rewrite(t, func() { f.cfg.Spec.Kubernetes.Version = from })
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatal(err)
	}
	f.rewrite(t, func() { f.cfg.Spec.Kubernetes.Version = to })
	return f
}

func TestKubernetesUpgradeProvesVersionRequiresSnapshotAndResumes(t *testing.T) {
	f := upgradeFixture(t, "1.36.3", "1.36.4")
	before, _, _ := ReadProgress(f.path)
	upgrade := f.options
	upgrade.KubernetesUpgradeFrom = "1.36.3"
	failing := true
	calls := 0
	upgrade.Runner = func(_ context.Context, request Request) error {
		calls++
		args, err := phaseArguments(request)
		joined := strings.Join(args, " ")
		if err != nil || request.Phase != "health" || args[len(args)-1] != "kubernetes_upgrade.yaml" ||
			!strings.Contains(joined, `"bareplane_kubernetes_previous_version":"1.36.3"`) || !strings.Contains(joined, `"bareplane_kubernetes_upgrade_approved":true`) {
			t.Fatalf("unsafe upgrade arguments %v %v", args, err)
		}
		if failing {
			return errors.New("interrupted")
		}
		return nil
	}
	if err := Apply(context.Background(), upgrade); err == nil || !strings.Contains(err.Error(), "verified etcd snapshot") {
		t.Fatalf("upgrade ran without a snapshot: %v", err)
	}
	recentSnapshot(t, f, time.Now())
	// Serving-TLS receipts no longer block: the upgrade rebases them on nodes.
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.trust), "kubelet-tls-lab-control-1-"+strings.Repeat("ab", 32)+".json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), upgrade); err == nil {
		t.Fatal("interrupted upgrade accepted")
	}
	record, pending, err := ReadKubernetesUpgrade(f.path)
	if err != nil || !pending || record.From != "1.36.3" || record.To != "1.36.4" {
		t.Fatalf("interrupted upgrade not recorded: %+v %v", record, err)
	}
	if progress, _, _ := ReadProgress(f.path); progress.Contract != before.Contract {
		t.Fatal("an interrupted upgrade rebound progress")
	}
	normal := f.options
	normal.Runner = func(context.Context, Request) error { t.Fatal("ordinary apply ran mid-upgrade"); return nil }
	if err := Apply(context.Background(), normal); err == nil || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("ordinary apply accepted a pending upgrade: %v", err)
	}

	// Resuming does not demand a fresh snapshot: the record proves one existed.
	stateDir := filepath.Dir(f.trust)
	if err := os.RemoveAll(filepath.Join(stateDir, SnapshotDirectory)); err != nil {
		t.Fatal(err)
	}
	failing = false
	if err := Apply(context.Background(), upgrade); err != nil {
		t.Fatal(err)
	}
	after, _, _ := ReadProgress(f.path)
	if after.Contract == before.Contract || after.Trust != before.Trust || after.Completed != len(phases) || after.Active != "" {
		t.Fatalf("upgrade did not rebind progress: %+v", after)
	}
	if _, pending, _ := ReadKubernetesUpgrade(f.path); pending {
		t.Fatal("upgrade record remained")
	}
	calls = 0
	if err := Apply(context.Background(), upgrade); err != nil || calls != 0 {
		t.Fatalf("repeated upgrade ran %d plays: %v", calls, err)
	}
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatalf("health rerun failed after the upgrade: %v", err)
	}
}

func TestKubernetesUpgradeRefusals(t *testing.T) {
	never := func(context.Context, Request) error { t.Fatal("unsafe upgrade executed"); return nil }

	f := upgradeFixture(t, "1.36.3", "1.36.4")
	recentSnapshot(t, f, time.Now())
	for from, want := range map[string]string{"1.36.2": "more than spec.kubernetes.version", "1.36.4": "already runs", "1.34.9": "only between reviewed"} {
		options := f.options
		options.KubernetesUpgradeFrom = from
		options.Runner = never
		if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("from %s: %v", from, err)
		}
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.trust), "kubelet-tls-lab-control-1-"+strings.Repeat("ab", 32)+".json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := f.options
	options.KubernetesUpgradeFrom = "1.36.3"
	options.CiliumUpgrade = true
	options.Runner = never
	if err := Apply(context.Background(), options); err == nil {
		t.Fatal("mixed maintenance accepted")
	}

	down := upgradeFixture(t, "1.36.4", "1.36.3")
	recentSnapshot(t, down, time.Now())
	options = down.options
	options.KubernetesUpgradeFrom = "1.36.4"
	options.Runner = never
	if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("downgrade accepted: %v", err)
	}
}

func TestKubernetesUpgradeRunnerRejectsUnsafeRequests(t *testing.T) {
	for _, request := range []Request{
		{Phase: "join", KubernetesUpgradeFrom: "1.36.3"},
		{Phase: "health", KubernetesUpgradeFrom: "1.34.0"},
		{Phase: "health", KubernetesUpgradeFrom: "1.36.3", Limit: "lab-control-1"},
		{Phase: "health", KubernetesUpgradeFrom: "1.36.3", CiliumUpgradeFrom: "1.20.0"},
	} {
		if _, err := phaseArguments(request); err == nil {
			t.Fatalf("unsafe request accepted: %+v", request)
		}
	}
}
