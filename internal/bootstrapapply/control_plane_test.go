package bootstrapapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dipeshbabu/bareplane/internal/config"
)

const control2Key = "192.0.2.12 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIControl2\n"

func controlPlaneFixture(t *testing.T) fixture {
	t.Helper()
	f := newFixture(t)
	f.rewrite(t, func() {
		f.cfg.Spec.Nodes = []config.NodeGroup{
			{Name: "control", Role: "control-plane", Count: 3, CPU: 2, MemoryGB: 4, DiskGB: 24},
			{Name: "worker", Role: "worker", Count: 1, CPU: 2, MemoryGB: 3, DiskGB: 24},
		}
		f.cfg.Spec.Bootstrap.SSH.Hosts = map[string]string{"lab-control-1": "192.0.2.11", "lab-control-2": "192.0.2.12",
			"lab-control-3": "192.0.2.13", "lab-worker-1": "192.0.2.14"}
	})
	keys := controlKey + control2Key + "192.0.2.13 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIControl3\n192.0.2.14 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIWorker\n"
	if err := os.WriteFile(f.trust, []byte("# managed\n"+keys), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), f.options); err != nil {
		t.Fatal(err)
	}
	return f
}

func recentSnapshot(t *testing.T, f fixture, taken time.Time) {
	t.Helper()
	id := taken.UTC().Format("20060102T150405Z") + "-0a1b2c3d"
	target, err := PrepareSnapshot(f.path, id)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("snapshot-bytes")
	digest := sha256.Sum256(data)
	if err := os.WriteFile(filepath.Join(target, "snapshot.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	metadata := fmt.Sprintf(`{"version":1,"id":%q,"cluster":"lab","member":"lab-control-1","kubernetes":"1.36.4","etcd_image":"registry.k8s.io/etcd:3.6.5-0","ca_sha256":%q,"sha256":%q,"size":%d,"revision":10,"total_keys":5,"hash":1,"restore_verified":true}`,
		id, strings.Repeat("ab", 32), hex.EncodeToString(digest[:]), len(data))
	if err := os.WriteFile(filepath.Join(target, "snapshot.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestControlPlaneReplacementRequiresSnapshotThenRetiresAndRejoins(t *testing.T) {
	f := controlPlaneFixture(t)
	before, _, _ := ReadProgress(f.path)
	var calls []call
	replace := f.options
	replace.ReplaceWorker = "lab-control-2"
	replace.ReplaceControlPlane = true
	replace.Runner = recordingRunner(t, &calls, nil)

	if err := Apply(context.Background(), replace); err == nil || !strings.Contains(err.Error(), "verified etcd snapshot") {
		t.Fatalf("retire ran without a snapshot: %v", err)
	}
	recentSnapshot(t, f, time.Now().Add(-48*time.Hour))
	if err := Apply(context.Background(), replace); err == nil || !strings.Contains(err.Error(), "verified etcd snapshot") {
		t.Fatalf("retire accepted a stale snapshot: %v", err)
	}
	recentSnapshot(t, f, time.Now().Add(-time.Hour))
	if err := Apply(context.Background(), replace); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []call{{"health", "", "control_plane_retire.yaml"}}) {
		t.Fatalf("retire ran %v", calls)
	}
	record, pending, err := ReadWorkerReplacement(f.path)
	if err != nil || !pending || record.Role != "control-plane" || record.Node != "lab-control-2" {
		t.Fatalf("control-plane retirement not recorded: %+v %v", record, err)
	}

	worker := f.options
	worker.ReplaceWorker = "lab-control-2"
	worker.Runner = recordingRunner(t, &calls, nil)
	if err := Apply(context.Background(), worker); err == nil || !strings.Contains(err.Error(), "replace-control-plane") {
		t.Fatalf("the worker workflow continued a control-plane replacement: %v", err)
	}

	rotated := strings.Replace(control2Key, "Control2", "Control2New", 1)
	data, _ := os.ReadFile(f.trust)
	if err := os.WriteFile(f.trust, []byte(strings.Replace(string(data), control2Key, rotated, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	calls = nil
	if err := Apply(context.Background(), replace); err != nil {
		t.Fatal(err)
	}
	want := []call{
		{"host_prepare", "lab-control-2", "host_prepare.yaml"},
		{"kubernetes_install", "lab-control-2", "kubernetes_install.yaml"},
		{"api_vip", "", "api_vip.yaml"},
		{"join", "lab-control-1,lab-control-2", "join.yaml"},
		{"health", "", "health.yaml"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("rejoin ran %v, want %v", calls, want)
	}
	after, _, _ := ReadProgress(f.path)
	if after.Trust == before.Trust || after.Contract != before.Contract {
		t.Fatalf("progress not rebound: %+v", after)
	}
	if _, pending, _ := ReadWorkerReplacement(f.path); pending {
		t.Fatal("replacement record remained")
	}
}

func TestControlPlaneReplacementRefusesPrimaryWorkersAndSmallClusters(t *testing.T) {
	f := controlPlaneFixture(t)
	recentSnapshot(t, f, time.Now())
	never := func(context.Context, Request) error { t.Fatal("unsafe replacement executed"); return nil }
	for node, want := range map[string]string{"lab-control-1": "primary control plane", "lab-worker-1": "use the worker replacement"} {
		options := f.options
		options.ReplaceWorker = node
		options.ReplaceControlPlane = true
		options.Runner = never
		if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", node, err)
		}
	}
	options := f.options
	options.ReplaceWorker = "lab-control-2"
	options.Runner = never
	if err := Apply(context.Background(), options); err == nil || !strings.Contains(err.Error(), "use the control-plane replacement") {
		t.Fatalf("the worker workflow accepted a control plane: %v", err)
	}

	small := workerFixture(t)
	options = small.options
	options.ReplaceWorker = "lab-control-1"
	options.ReplaceControlPlane = true
	options.Runner = never
	if err := Apply(context.Background(), options); err == nil {
		t.Fatal("a single control plane was replaced")
	}
}

func TestControlPlaneRunnerAllowsVIPOnlyForControlPlaneRejoins(t *testing.T) {
	request := Request{Phase: "api_vip", ReplaceWorker: "lab-control-2", ReplaceStage: "join", ReplaceControlPlane: true}
	if _, err := phaseArguments(request); err != nil {
		t.Fatalf("control-plane VIP phase refused: %v", err)
	}
	request.ReplaceControlPlane = false
	if _, err := phaseArguments(request); err == nil {
		t.Fatal("a worker rejoin ran the VIP phase")
	}
	request = Request{Phase: "api_vip", ReplaceWorker: "lab-control-2", ReplaceStage: "join", ReplaceControlPlane: true, Limit: "lab-control-2"}
	if _, err := phaseArguments(request); err == nil {
		t.Fatal("a limited VIP phase was accepted")
	}
	args, err := phaseArguments(Request{Phase: "health", ReplaceWorker: "lab-control-2", ReplaceStage: "retire", ReplaceControlPlane: true})
	if err != nil || args[len(args)-1] != "control_plane_retire.yaml" || !strings.Contains(strings.Join(args, " "), `"bareplane_control_plane_node":"lab-control-2"`) {
		t.Fatalf("unexpected retire arguments %v %v", args, err)
	}
}
