package bootstrapapply

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/project"
	"github.com/dipeshbabu/bareplane/internal/render/ansible"
	"gopkg.in/yaml.v3"
)

// rewrite replaces the fixture configuration and its rendered bundle.
func (f *fixture) rewrite(t *testing.T, mutate func()) {
	t.Helper()
	settings := *f.cfg.Spec.Kubernetes
	f.cfg.Spec.Kubernetes = &settings
	mutate()
	encoded, err := yaml.Marshal(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := ansible.RenderBundle(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := project.ReplaceGeneratedTree(f.bundle, "bootstrap", files); err != nil {
		t.Fatal(err)
	}
}

func ciliumFixture(t *testing.T, from string) fixture {
	t.Helper()
	f := newFixture(t)
	f.rewrite(t, func() { f.cfg.Spec.Kubernetes.CiliumVersion = from })
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCiliumUpgradeProvesPreviousVersionAndRebindsOnlyAfterSuccess(t *testing.T) {
	f := ciliumFixture(t, "1.20.0")
	before, _, err := ReadProgress(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.rewrite(t, func() { f.cfg.Spec.Kubernetes.CiliumVersion = "1.20.1" })

	blind := f.options
	blind.Runner = func(context.Context, Request) error {
		t.Fatal("blind apply ran with a changed Cilium version")
		return nil
	}
	if err := Apply(context.Background(), blind); err == nil {
		t.Fatal("bootstrap apply accepted a Cilium version change")
	}

	upgrade := f.options
	upgrade.CiliumUpgrade = true
	failing := true
	var calls int
	upgrade.Runner = func(_ context.Context, request Request) error {
		calls++
		args, err := phaseArguments(request)
		joined := strings.Join(args, " ")
		if err != nil || request.Phase != "health" || request.CiliumUpgradeFrom != "1.20.0" || args[len(args)-1] != "cilium_upgrade.yaml" ||
			!strings.Contains(joined, `"bareplane_cilium_previous_version":"1.20.0"`) || !strings.Contains(joined, `"bareplane_cilium_upgrade_approved":true`) {
			t.Fatalf("unsafe Cilium upgrade arguments: %v %v", args, err)
		}
		if failing {
			return errors.New("interrupted")
		}
		return nil
	}
	if err := Apply(context.Background(), upgrade); err == nil {
		t.Fatal("interrupted upgrade accepted")
	}
	if progress, _, _ := ReadProgress(f.path); progress.Contract != before.Contract {
		t.Fatal("a failed upgrade rebound bootstrap progress")
	}
	failing = false
	if err := Apply(context.Background(), upgrade); err != nil {
		t.Fatal(err)
	}
	after, _, err := ReadProgress(f.path)
	if err != nil || after.Contract == before.Contract || after.Completed != len(phases) || after.Active != "" || after.Trust != before.Trust {
		t.Fatalf("upgrade did not rebind progress: before=%+v after=%+v err=%v", before, after, err)
	}

	// The rebound cluster accepts ordinary health-only apply again, and a
	// repeated upgrade is a no-op that never runs a play.
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if err := Apply(context.Background(), upgrade); err != nil || calls != 0 {
		t.Fatalf("repeated upgrade ran %d plays: %v", calls, err)
	}
}

func TestCiliumUpgradeRefusesOtherDriftDowngradesAndUnfinishedBootstrap(t *testing.T) {
	f := ciliumFixture(t, "1.20.0")
	f.rewrite(t, func() {
		f.cfg.Spec.Kubernetes.CiliumVersion = "1.20.1"
		f.cfg.Spec.Kubernetes.APIVIP = "192.0.2.101"
	})
	upgrade := f.options
	upgrade.CiliumUpgrade = true
	upgrade.Runner = func(context.Context, Request) error { t.Fatal("upgrade adopted unrelated drift"); return nil }
	if err := Apply(context.Background(), upgrade); err == nil || !strings.Contains(err.Error(), "more than spec.kubernetes.ciliumVersion") {
		t.Fatalf("unrelated drift accepted: %v", err)
	}

	down := ciliumFixture(t, "1.20.1")
	down.rewrite(t, func() { down.cfg.Spec.Kubernetes.CiliumVersion = "1.20.0" })
	options := down.options
	options.CiliumUpgrade = true
	options.Runner = upgrade.Runner
	if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("downgrade accepted: %v", err)
	}

	fresh := newFixture(t)
	options = fresh.options
	options.CiliumUpgrade = true
	options.Runner = upgrade.Runner
	if err := Apply(context.Background(), options); err == nil {
		t.Fatal("upgrade ran before bootstrap completed")
	}
	options.KubeletServingTLS = true
	if err := Apply(context.Background(), options); err == nil {
		t.Fatal("mixed maintenance accepted")
	}
}

func TestCiliumUpgradeRunnerRejectsUnreviewedOrMixedRequests(t *testing.T) {
	for _, request := range []Request{
		{Phase: "cilium", CiliumUpgradeFrom: "1.20.0"},
		{Phase: "health", CiliumUpgradeFrom: "1.19.9"},
		{Phase: "health", CiliumUpgradeFrom: "1.20.0", KubeletServingTLS: true},
		{Phase: "health", CiliumUpgradeFrom: "1.20.0", EtcdSnapshotID: testSnapshotID},
		{Phase: "health", CiliumUpgradeFrom: "1.20.0", RecoveryID: strings.Repeat("a", 32)},
	} {
		if _, err := phaseArguments(request); err == nil {
			t.Fatalf("unsafe Cilium runner request accepted: %+v", request)
		}
	}
}
