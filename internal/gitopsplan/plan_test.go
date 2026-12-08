package gitopsplan

import (
	"strings"
	"testing"
)

const argoDeployment = "kind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n        - name: server\n          image: quay.io/argoproj/argocd:%s\n"

func argo(version string) map[string][]byte {
	return map[string][]byte{
		"components/argocd/upstream.yaml": []byte(strings.Replace(argoDeployment, "%s", version, 1)),
		"components/argocd/crds.yaml":     []byte("kind: CustomResourceDefinition\nmetadata:\n  name: applications.argoproj.io\n# " + version + "\n"),
		"bootstrap/root.yaml":             []byte("kind: Application\n"),
	}
}

func merge(parts ...map[string][]byte) map[string][]byte {
	out := map[string][]byte{}
	for _, part := range parts {
		for name, content := range part {
			out[name] = content
		}
	}
	return out
}

var waves = map[string]int{"argocd": -30, "cert-manager": -20, "metrics-server": -10}

func TestDiffUnchanged(t *testing.T) {
	if plan := Diff(argo("v3.5.2"), argo("v3.5.2"), waves); !plan.Unchanged() || len(plan.Refusals) != 0 {
		t.Fatalf("identical exports differ: %+v", plan)
	}
}

func TestDiffAllowsPatchAndSingleMinorUpgradesWithCRDsFirst(t *testing.T) {
	metrics := func(version string) map[string][]byte {
		return map[string][]byte{"components/metrics-server/deployment.yaml": []byte("      - image: registry.k8s.io/metrics-server/metrics-server:" + version + "\n")}
	}
	plan := Diff(merge(argo("v3.5.2"), metrics("v0.9.0")), merge(argo("v3.6.0"), metrics("v0.9.1")), waves)
	if len(plan.Refusals) != 0 || len(plan.Components) != 2 {
		t.Fatalf("supported upgrade refused: %+v", plan)
	}
	first := plan.Components[0]
	if first.Name != "argocd" || !first.CRDsChanged || len(first.Versions) != 1 || first.Versions[0].Direction != "upgrade" ||
		first.Versions[0].From != "v3.5.2" || first.Versions[0].To != "v3.6.0" {
		t.Fatalf("Argo CD CRD upgrade not ordered first: %+v", plan.Components)
	}
	if plan.Components[1].Versions[0].Direction != "upgrade" {
		t.Fatalf("metrics-server upgrade not detected: %+v", plan.Components[1])
	}
}

func TestDiffRefusesUnsupportedCRDComponentJumps(t *testing.T) {
	for name, test := range map[string]struct{ from, to, want string }{
		"skipped minor":    {"v3.5.2", "v3.7.0", "skips a minor"},
		"major":            {"v3.5.2", "v4.0.0", "skips a minor"},
		"minor rollback":   {"v3.6.0", "v3.5.2", "rolls back across a minor"},
		"incomparable tag": {"v3.5.2", "latest", "not a comparable release"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := Diff(argo(test.from), argo(test.to), waves)
			if len(plan.Refusals) != 1 || !strings.Contains(plan.Refusals[0], test.want) {
				t.Fatalf("refusals %v do not mention %q", plan.Refusals, test.want)
			}
		})
	}
}

func TestDiffAllowsPatchRollbackAndWarnsForStatelessRollbacksAndRemovals(t *testing.T) {
	if plan := Diff(argo("v3.5.3"), argo("v3.5.2"), waves); len(plan.Refusals) != 0 || plan.Components[0].Versions[0].Direction != "downgrade" {
		t.Fatalf("same-minor rollback refused: %+v", plan)
	}
	previous := merge(argo("v3.5.2"), map[string][]byte{
		"components/external-dns/deployment.yaml":   []byte("image: registry.k8s.io/external-dns/external-dns:v0.22.0\n"),
		"components/metrics-server/deployment.yaml": []byte("image: registry.k8s.io/metrics-server/metrics-server:v0.9.1\n"),
	})
	next := merge(argo("v3.5.2"), map[string][]byte{
		"components/metrics-server/deployment.yaml": []byte("image: registry.k8s.io/metrics-server/metrics-server:v0.9.0\n"),
	})
	plan := Diff(previous, next, waves)
	joined := strings.Join(plan.Warnings, "\n")
	if len(plan.Refusals) != 0 || !strings.Contains(joined, "external-dns: the component is removed") || !strings.Contains(joined, "metrics-server: registry.k8s.io/metrics-server/metrics-server is rolled back v0.9.1 -> v0.9.0") {
		t.Fatalf("missing warnings: %+v", plan)
	}
}

func TestDiffFromNoPreviousExportAddsEverything(t *testing.T) {
	plan := Diff(nil, argo("v3.5.2"), waves)
	if plan.Unchanged() || len(plan.Refusals) != 0 {
		t.Fatalf("initial export plan: %+v", plan)
	}
	added := 0
	for _, component := range plan.Components {
		added += len(component.Added)
	}
	if added != 3 {
		t.Fatalf("expected three added files, got %d", added)
	}
}

func TestImagesIgnoreDigestsAndQuotes(t *testing.T) {
	found := images(map[string][]byte{"a": []byte(`  image: "quay.io/jetstack/cert-manager-controller:v1.21.1@sha256:` + strings.Repeat("a", 64) + `"` + "\n")})
	if found["quay.io/jetstack/cert-manager-controller"] != "v1.21.1" {
		t.Fatalf("unexpected images %v", found)
	}
}
