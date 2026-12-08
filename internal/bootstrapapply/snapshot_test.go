package bootstrapapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testSnapshotID = "20261208T101500Z-0a1b2c3d"

func TestSnapshotIdentifiers(t *testing.T) {
	id, err := NewSnapshotID(time.Date(2026, 12, 8, 10, 15, 0, 0, time.FixedZone("x", 3600)))
	if err != nil || !strings.HasPrefix(id, "20261208T091500Z-") || !ValidSnapshotID(id) {
		t.Fatalf("id=%q err=%v", id, err)
	}
	for _, value := range []string{"", "20261208T091500Z", "20261208T091500Z-ABCDEF12", "../20261208T091500Z-0a1b2c3d", "20261208T091500Z-0a1b2c3d\n"} {
		if ValidSnapshotID(value) {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestSnapshotRequiresCompletedBootstrapAndExclusiveMode(t *testing.T) {
	f := newFixture(t)
	f.options.EtcdSnapshotID = testSnapshotID
	f.options.Runner = func(context.Context, Request) error { t.Fatal("snapshot replayed unfinished bootstrap"); return nil }
	if err := Apply(context.Background(), f.options); err == nil || !strings.Contains(err.Error(), "completed") {
		t.Fatalf("unfinished bootstrap accepted: %v", err)
	}
	for _, mutate := range []func(*Options){
		func(o *Options) { o.KubeletServingTLS = true },
		func(o *Options) { o.RecoverCredentials = true },
		func(o *Options) { o.EtcdSnapshotID = "latest" },
	} {
		options := f.options
		mutate(&options)
		if err := Apply(context.Background(), options); err == nil {
			t.Fatal("mixed or invalid snapshot mode accepted")
		}
	}
}

func TestSnapshotUsesOneClosedPlayAndDiscardsFailedAttempts(t *testing.T) {
	f := initializedResetFixture(t)
	f.options.EtcdSnapshotID = testSnapshotID
	target := filepath.Join(filepath.Dir(f.path), ".bareplane", "state", "bootstrap", SnapshotDirectory, testSnapshotID)
	f.options.Runner = func(_ context.Context, request Request) error {
		args, err := phaseArguments(request)
		joined := strings.Join(args, " ")
		if err != nil || request.Phase != "health" || args[len(args)-1] != "etcd_snapshot.yaml" ||
			!strings.Contains(joined, `"bareplane_etcd_snapshot_approved":true`) || !strings.Contains(joined, testSnapshotID) {
			t.Fatalf("unsafe snapshot runner arguments: %v %v", args, err)
		}
		if err := os.WriteFile(filepath.Join(target, "snapshot.db"), []byte("partial secret data"), 0o600); err != nil {
			t.Fatal(err)
		}
		return errors.New("interrupted")
	}
	if err := Apply(context.Background(), f.options); err == nil {
		t.Fatal("interrupted snapshot accepted")
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed snapshot data was kept: %v", err)
	}
	progress, _, err := ReadProgress(f.path)
	if err != nil || progress.Completed != len(phases) {
		t.Fatalf("snapshot failure changed bootstrap completion: %+v %v", progress, err)
	}
}

func TestSnapshotRunnerRejectsMixedOwnershipAndUnapprovedPhase(t *testing.T) {
	for _, request := range []Request{
		{Phase: "join", EtcdSnapshotID: testSnapshotID},
		{Phase: "health", EtcdSnapshotID: "latest"},
		{Phase: "health", EtcdSnapshotID: testSnapshotID, KubeletServingTLS: true},
		{Phase: "health", EtcdSnapshotID: testSnapshotID, Argo: &ArgoRequest{}},
		{Phase: "health", EtcdSnapshotID: testSnapshotID, RecoveryID: strings.Repeat("a", 32)},
		{Phase: "etcd_snapshot"},
	} {
		if _, err := phaseArguments(request); err == nil {
			t.Fatalf("unsafe snapshot runner request accepted: %+v", request)
		}
	}
}

func writeSnapshot(t *testing.T, data []byte, numbersQuoted bool) (string, string) {
	t.Helper()
	f := newFixture(t)
	target, err := PrepareSnapshot(f.path, testSnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareSnapshot(f.path, testSnapshotID); err == nil {
		t.Fatal("snapshot identifier reuse accepted")
	}
	if err := os.WriteFile(filepath.Join(target, "snapshot.db"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("snapshot-bytes"))
	number := func(value int64) string {
		if numbersQuoted {
			return fmt.Sprintf("%q", fmt.Sprint(value))
		}
		return fmt.Sprint(value)
	}
	metadata := fmt.Sprintf(`{"version": 1, "id": %q, "cluster": "homelab", "member": "homelab-control-plane-1", "kubernetes": "1.36.4",
"etcd_image": "registry.k8s.io/etcd:3.6.5-0", "ca_sha256": %q, "sha256": %q, "size": %s, "revision": %s, "total_keys": %s, "hash": %s, "restore_verified": true}`,
		testSnapshotID, strings.Repeat("ab", 32), hex.EncodeToString(digest[:]), number(14), number(812), number(431), number(3735928559))
	if err := os.WriteFile(filepath.Join(target, "snapshot.json"), []byte(metadata), 0o644); err != nil {
		t.Fatal(err)
	}
	return f.path, target
}

func TestVerifySnapshotBindsDigestAndRestrictsPermissions(t *testing.T) {
	for _, quoted := range []bool{false, true} {
		path, target := writeSnapshot(t, []byte("snapshot-bytes"), quoted)
		record, err := VerifySnapshot(path, "homelab", testSnapshotID)
		if err != nil {
			t.Fatal(err)
		}
		if record.Revision.String() != "812" || record.TotalKeys.String() != "431" || record.Path != filepath.Join(target, "snapshot.db") {
			t.Fatalf("unexpected record %+v", record)
		}
		if runtime.GOOS != "windows" {
			for _, name := range []string{"snapshot.db", "snapshot.json"} {
				if info, err := os.Stat(filepath.Join(target, name)); err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("%s is not owner-only: %v %v", name, info.Mode(), err)
				}
			}
		}
	}
}

func TestVerifySnapshotRefusesMismatches(t *testing.T) {
	path, _ := writeSnapshot(t, []byte("tampered-bytes"), false)
	if _, err := VerifySnapshot(path, "homelab", testSnapshotID); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("tampered snapshot accepted: %v", err)
	}
	path, _ = writeSnapshot(t, []byte("snapshot-bytes"), false)
	if _, err := VerifySnapshot(path, "other", testSnapshotID); err == nil {
		t.Fatal("snapshot for another cluster accepted")
	}
	if _, err := VerifySnapshot(path, "homelab", "20261208T101500Z-ffffffff"); err == nil {
		t.Fatal("missing snapshot accepted")
	}
}
