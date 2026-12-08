package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitOpsPlanAgainstRenderedExport(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "gitops-fixture.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, "bareplane.yaml")
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"gitops", "plan", configPath}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "previous export: none") {
		t.Fatalf("initial plan: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "gitops")); !os.IsNotExist(err) {
		t.Fatal("gitops plan wrote an export")
	}
	if code := Run([]string{"gitops", "render", configPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("render failed: %s", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"gitops", "plan", configPath}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "unchanged") {
		t.Fatalf("plan after render: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// An edited export is never silently compared or adopted.
	var edited string
	filepath.WalkDir(filepath.Join(dir, "gitops", "components"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && edited == "" {
			edited = path
		}
		return nil
	})
	if edited == "" {
		t.Fatal("no rendered component file found")
	}
	if err := os.WriteFile(edited, []byte("# user edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"gitops", "plan", configPath}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "not an intact Bareplane export") {
		t.Fatalf("edited export accepted: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}
