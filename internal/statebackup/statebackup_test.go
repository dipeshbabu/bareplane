package statebackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var fixedTime = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newProject(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	example, err := os.ReadFile(filepath.Join("..", "..", "examples", "bareplane.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "bareplane.yaml")
	writeFile(t, config, string(example))
	state := filepath.Join(dir, ".bareplane", "state")
	for _, directory := range []string{filepath.Join(dir, ".bareplane"), state, filepath.Join(state, "bootstrap"), filepath.Join(state, "terraform")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(state, "terraform", "terraform.tfstate"), `{"secret":"provider-token"}`)
	writeFile(t, filepath.Join(state, "bootstrap", "progress.json"), "{}\n")
	writeFile(t, filepath.Join(state, "bootstrap", "known_hosts"), "192.0.2.11 ssh-ed25519 AAAA\n")
	writeFile(t, filepath.Join(state, "bootstrap", "admin.conf"), "kind: Config\n")
	writeFile(t, filepath.Join(state, "bootstrap", "logs", "health-1.log"), "private log")
	writeFile(t, filepath.Join(state, "bootstrap", "etcd-snapshots", "x", "snapshot.db"), "snapshot")
	writeFile(t, filepath.Join(state, "bootstrap", "ansible-local", "scratch"), "tmp")
	output := filepath.Join(t.TempDir(), "backups")
	if err := os.Mkdir(output, 0o700); err != nil {
		t.Fatal(err)
	}
	return config, output
}

func TestCreateVerifyRestoreRoundTrip(t *testing.T) {
	config, output := newProject(t)
	result, err := Create(config, output, fixedTime)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(result.Path) != "bareplane-state-homelab-20261208T120000Z.tar.gz" {
		t.Fatalf("unexpected archive name %s", result.Path)
	}
	var paths []string
	for _, entry := range result.Manifest.Files {
		paths = append(paths, entry.Path)
	}
	want := "config/bareplane.yaml,state/bootstrap/admin.conf,state/bootstrap/known_hosts,state/bootstrap/progress.json,state/terraform/terraform.tfstate"
	if strings.Join(paths, ",") != want {
		t.Fatalf("archived %v, want %s (logs, scratch, snapshots, locks and receipts excluded)", paths, want)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(result.Path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("archive is not owner-only: %v %v", info.Mode(), err)
		}
	}
	if entries, _ := os.ReadDir(output); len(entries) != 1 {
		t.Fatalf("staging files remained: %v", entries)
	}
	if _, err := Create(config, output, fixedTime); err == nil {
		t.Fatal("an existing archive was replaced")
	}

	status, err := Inspect(config)
	if err != nil || !status.Present || !status.Current {
		t.Fatalf("fresh backup not reported current: %+v %v", status, err)
	}
	writeFile(t, filepath.Join(filepath.Dir(config), ".bareplane", "state", "terraform", "terraform.tfstate"), `{"secret":"changed"}`)
	if status, err := Inspect(config); err != nil || status.Current {
		t.Fatalf("changed state not reported stale: %+v %v", status, err)
	}

	target := filepath.Join(t.TempDir(), "restored")
	if _, _, err := Restore(result.Path, target, "other"); err == nil {
		t.Fatal("restore accepted the wrong cluster approval")
	}
	manifest, restoredConfig, err := Restore(result.Path, target, "homelab")
	if err != nil || manifest.Cluster != "homelab" || restoredConfig != filepath.Join(target, "bareplane.yaml") {
		t.Fatalf("restore failed: %v %v", restoredConfig, err)
	}
	data, err := os.ReadFile(filepath.Join(target, ".bareplane", "state", "terraform", "terraform.tfstate"))
	if err != nil || string(data) != `{"secret":"provider-token"}` {
		t.Fatalf("restored state differs: %q %v", data, err)
	}
	if _, _, err := Restore(result.Path, target, "homelab"); err == nil {
		t.Fatal("restore merged into a non-empty directory")
	}
}

func TestCreateRefusesUnsafeOutputAndActiveOperations(t *testing.T) {
	config, _ := newProject(t)
	inside := filepath.Join(filepath.Dir(config), ".bareplane", "state")
	if _, err := Create(config, inside, fixedTime); err == nil {
		t.Fatal("backup was written inside private state")
	}
	if _, err := Create(config, filepath.Join(t.TempDir(), "missing"), fixedTime); err == nil {
		t.Fatal("missing output directory accepted")
	}
	lock := filepath.Join(filepath.Dir(config), ".bareplane", "state", "bootstrap", ".operation.lock")
	writeFile(t, filepath.Join(lock, "owner.json"), `{"version":1,"operation":"apply","pid":1,"token":"`+strings.Repeat("a", 64)+`"}`)
	if _, err := Create(config, t.TempDir(), fixedTime); err == nil {
		t.Fatal("backup ran during an active bootstrap operation")
	}
}

func TestCreateRefusesLinksInState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	config, output := newProject(t)
	link := filepath.Join(filepath.Dir(config), ".bareplane", "state", "bootstrap", "redirect")
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(config, output, fixedTime); err == nil || !strings.Contains(err.Error(), "links") {
		t.Fatalf("symlinked state accepted: %v", err)
	}
}

// rewrite builds an archive from members, optionally editing the manifest.
func rewrite(t *testing.T, source string, edit func(*Manifest, map[string][]byte) []string) string {
	t.Helper()
	members := map[string][]byte{}
	var manifest Manifest
	file, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(compressed)
	for {
		header, err := reader.Next()
		if err != nil {
			break
		}
		var buffer bytes.Buffer
		if _, err := buffer.ReadFrom(reader); err != nil {
			t.Fatal(err)
		}
		if header.Name == ManifestName {
			if err := json.Unmarshal(buffer.Bytes(), &manifest); err != nil {
				t.Fatal(err)
			}
			continue
		}
		members[header.Name] = buffer.Bytes()
	}
	file.Close()
	order := edit(&manifest, members)
	target := filepath.Join(t.TempDir(), "edited.tar.gz")
	out, err := os.Create(target)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(out)
	writer := tar.NewWriter(gz)
	encoded, _ := json.Marshal(manifest)
	for _, name := range append([]string{ManifestName}, order...) {
		content := encoded
		if name != ManifestName {
			content = members[name]
		}
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		writer.Write(content)
	}
	writer.Close()
	gz.Close()
	out.Close()
	return target
}

func TestVerifyRejectsTamperingTraversalAndMissingMembers(t *testing.T) {
	config, output := newProject(t)
	result, err := Create(config, output, fixedTime)
	if err != nil {
		t.Fatal(err)
	}
	names := func(m *Manifest) []string {
		var out []string
		for _, entry := range m.Files {
			out = append(out, entry.Path)
		}
		return out
	}
	for name, edit := range map[string]func(*Manifest, map[string][]byte) []string{
		"tampered content": func(m *Manifest, members map[string][]byte) []string {
			members["state/terraform/terraform.tfstate"] = []byte(`{"secret":"provider-tokeX"}`)
			return names(m)
		},
		"missing member": func(m *Manifest, members map[string][]byte) []string {
			return names(m)[:len(m.Files)-1]
		},
		"extra member": func(m *Manifest, members map[string][]byte) []string {
			members["state/extra"] = []byte("x")
			return append(names(m), "state/extra")
		},
		"traversal": func(m *Manifest, members map[string][]byte) []string {
			m.Files[1].Path = "state/../../../etc/cron.d/x"
			members[m.Files[1].Path] = members["state/bootstrap/admin.conf"]
			m.Digest = treeDigest(m.Cluster, m.Files)
			return names(m)
		},
		"digest mismatch": func(m *Manifest, members map[string][]byte) []string {
			m.Cluster = "other"
			return names(m)
		},
	} {
		t.Run(name, func(t *testing.T) {
			edited := rewrite(t, result.Path, edit)
			if _, err := Verify(edited); err == nil {
				t.Fatal("unsafe archive verified")
			}
			target := filepath.Join(t.TempDir(), "restore")
			if _, _, err := Restore(edited, target, "homelab"); err == nil {
				t.Fatal("unsafe archive restored")
			}
			if _, err := os.Stat(target); err == nil {
				t.Fatal("restore created output before verifying the archive")
			}
		})
	}
}
