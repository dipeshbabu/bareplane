// Package gitops renders public, user-owned desired state without network or
// filesystem access. Runtime bootstrap state is deliberately not an input.
package gitops

import (
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const ArgoVersion = "3.5.2"
const CertManagerVersion = "1.21.1"

//go:embed assets
var assets embed.FS

// ApplicationName stays within label-length limits without colliding when
// cluster names share a long prefix. The hash includes the complete identity.
func ApplicationName(cluster, component string) string {
	name := cluster + "-" + component
	if len(name) <= 63 {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	return strings.TrimRight(name[:54], "-") + fmt.Sprintf("-%x", digest[:4])
}

func Render(cfg config.Config) (map[string][]byte, error) {
	if err := cfg.ValidateGitOps(); err != nil {
		return nil, err
	}
	resolved, err := cfg.ResolvePlatform()
	if err != nil {
		return nil, err
	}
	if err := resolved.RequireAvailable(false); err != nil {
		return nil, err
	}
	// DNS labels can still be YAML booleans, numbers or timestamps. Marshal the
	// validated identifier as a string scalar; ordinary names keep their exact
	// existing bytes while ambiguous names receive the required quoting.
	clusterYAML, err := yaml.Marshal(cfg.Metadata.Name)
	if err != nil {
		return nil, fmt.Errorf("encode cluster identifier: %w", err)
	}
	clusterScalar := strings.TrimSuffix(string(clusterYAML), "\n")
	components := resolved.GitOpsComponents()
	root := cfg.Spec.GitOps.RootPath
	switch strings.Split(root, "/")[0] {
	case "bootstrap", "components", "profiles", "readme.md":
		return nil, fmt.Errorf("spec.gitops.rootPath overlaps a reserved generated repository path")
	}
	files := make(map[string][]byte)
	for _, component := range components {
		payloadRoot := "components/" + component.ID
		if component.ID == "storage" && cfg.Spec.Storage != nil && cfg.Spec.Storage.Strategy == "existing-class" {
			payloadRoot = "components/storage-existing"
		}
		if err := fs.WalkDir(assets, "assets/"+component.ID, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return walkErr
			}
			data, err := assets.ReadFile(name)
			if err != nil {
				return err
			}
			// Asset placeholders are standalone annotation scalars, not embedded
			// inside scripts or already-quoted values (covered by an invariant test).
			data = []byte(strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "BAREPLANE_CLUSTER_NAME", clusterScalar))
			files[path.Join(payloadRoot, strings.TrimPrefix(name, "assets/"+component.ID+"/"))] = data
			return nil
		}); err != nil {
			return nil, fmt.Errorf("implemented component %s has no usable embedded payload: %w", component.ID, err)
		}
		if component.ID == "cert-manager" {
			if err := renderCertificateIssuers(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "metrics-server" {
			if err := renderMetricsResources(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "external-dns" {
			if err := renderDNS(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "observability" {
			if err := renderObservability(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "vault" {
			if err := renderVault(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "storage" {
			if err := renderStorage(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "postgres" {
			if err := renderPostgres(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "kafka" {
			if err := renderKafka(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "trino" {
			if err := renderTrino(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "spark" {
			if err := renderSpark(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "airflow" {
			if err := renderAirflow(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "redis" {
			if err := renderRedis(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "clickhouse" {
			if err := renderClickHouse(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "flink" {
			if err := renderFlinkDefaults(cfg, files); err != nil {
				return nil, err
			}
		}
		if component.ID == "superset" {
			if err := renderSuperset(cfg, files); err != nil {
				return nil, err
			}
		}
	}
	for _, component := range components {
		if component.ID == "secrets-sops" {
			if err := renderSOPS(cfg, files); err != nil {
				return nil, err
			}
		}
	}
	resources := make([]string, 0, len(components))
	componentNames := make([]string, 0, len(components))
	objects := map[string]any{
		"bootstrap/" + cfg.Metadata.Name + "-root-application.yaml": application(cfg, "root", root, "-30"),
	}
	for _, component := range components {
		name := "applications/" + component.ID + ".yaml"
		componentNames = append(componentNames, component.ID)
		resources = append(resources, name)
		sourcePath := "components/" + component.ID
		if component.ID == "storage" && cfg.Spec.Storage != nil && cfg.Spec.Storage.Strategy == "existing-class" {
			sourcePath = "components/storage-existing"
		}
		objects[path.Join(root, name)] = application(cfg, component.ID, sourcePath, strconv.Itoa(component.Wave), component.Namespace)
	}
	objects[path.Join(root, "kustomization.yaml")] = kustomization(resources...)
	for name, obj := range objects {
		data, err := yaml.Marshal(obj)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", name, err)
		}
		files[name] = data
	}
	files["readme.md"] = []byte(fmt.Sprintf(`# GitOps desired state for %s

Review these public files, then copy them into your user-controlled repository:
%s at revision %s. The root Application reads %s.

Do not initialize Git inside Bareplane's managed export. Copy the payload to a
separate checkout, excluding .bareplane-*.json ownership metadata. Bareplane
never commits or pushes this export. Re-rendering refuses edited/extra files.

Selected GitOps components: %s. Argo CD %s provides their reconciliation.
Cilium, kube-vip, CoreDNS, kubeadm and Linux stay bootstrap-owned.
No SSH keys, kubeconfig, Terraform state, Git credentials or secret values are
part of this repository. Empty Argo Secret declarations acquire values only at
runtime; never commit those values. Argo's required Redis cache is ephemeral.

The root Application is outside its own source path. Argo self-manages the same
reviewed control-plane manifests after handoff. Bootstrap may install only this
minimal control plane and the root Application, never the platform payload.
Automated synchronization is enabled with pruning and self-heal disabled for
initial handoff. Application deletion has no cascading resources finalizer.
Use the guarded handoff workflow; do not directly apply this
whole export. Rendering does not check repository reachability or cluster health.
`, cfg.Metadata.Name, cfg.Spec.GitOps.RepoURL, cfg.Spec.GitOps.Revision, root, strings.Join(componentNames, ", "), ArgoVersion))
	files["profiles/minimal/readme.md"] = []byte("# Minimal profile\n\nThe safe default selects Argo CD. Explicit component selections add implemented core integrations with their required TLS, credential references, retention acknowledgements and local-volume inventory. The selected components are listed in the root readme. AI and data profiles remain unavailable until their complete implementation and acceptance gates pass.\n")
	return files, nil
}

func kustomization(resources ...string) map[string]any {
	return map[string]any{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization", "resources": resources}
}

func application(cfg config.Config, component, sourcePath, wave string, namespaces ...string) map[string]any {
	namespace := "argocd"
	if len(namespaces) > 0 && namespaces[0] != "" {
		namespace = namespaces[0]
	}
	result := map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{
			"name": ApplicationName(cfg.Metadata.Name, component), "namespace": "argocd",
			"annotations": map[string]string{"argocd.argoproj.io/sync-wave": wave, "bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": component},
		},
		"spec": map[string]any{
			"project":     "default",
			"source":      map[string]string{"repoURL": cfg.Spec.GitOps.RepoURL, "targetRevision": cfg.Spec.GitOps.Revision, "path": sourcePath},
			"destination": map[string]string{"server": "https://kubernetes.default.svc", "namespace": namespace},
			"syncPolicy": map[string]any{
				"automated":   map[string]bool{"prune": false, "selfHeal": false, "allowEmpty": false},
				"syncOptions": []string{"ServerSideApply=true", "FailOnSharedResource=true", "DisableClientSideApplyMigration=true"},
				"retry":       map[string]any{"limit": 5, "backoff": map[string]string{"duration": "5s", "maxDuration": "1m"}},
			},
		},
	}
	if component == "argocd" {
		// The nonce is controller provenance, not Git desired state. Ignoring
		// only this annotation lets Argo self-manage without erasing the UID-
		// bound bootstrap receipt's ownership marker.
		result["spec"].(map[string]any)["ignoreDifferences"] = []map[string]any{{
			"group": "*", "kind": "*", "jsonPointers": []string{"/metadata/annotations/bareplane.io~1installation"},
		}}
		policy := result["spec"].(map[string]any)["syncPolicy"].(map[string]any)
		policy["syncOptions"] = append(policy["syncOptions"].([]string), "RespectIgnoreDifferences=true")
	}
	if component == "cert-manager" {
		result["spec"].(map[string]any)["ignoreDifferences"] = []map[string]any{
			{"group": "admissionregistration.k8s.io", "kind": "MutatingWebhookConfiguration", "name": "cert-manager-webhook", "jqPathExpressions": []string{".webhooks[].clientConfig.caBundle"}},
			{"group": "admissionregistration.k8s.io", "kind": "ValidatingWebhookConfiguration", "name": "cert-manager-webhook", "jqPathExpressions": []string{".webhooks[].clientConfig.caBundle"}},
		}
		policy := result["spec"].(map[string]any)["syncPolicy"].(map[string]any)
		policy["syncOptions"] = append(policy["syncOptions"].([]string), "RespectIgnoreDifferences=true")
	}
	if component == "metrics-server" {
		result["spec"].(map[string]any)["ignoreDifferences"] = []map[string]any{
			{"group": "apiregistration.k8s.io", "kind": "APIService", "name": "v1beta1.metrics.k8s.io", "jsonPointers": []string{"/spec/caBundle"}},
		}
		policy := result["spec"].(map[string]any)["syncPolicy"].(map[string]any)
		policy["syncOptions"] = append(policy["syncOptions"].([]string), "RespectIgnoreDifferences=true")
	}
	if component == "redis" || component == "clickhouse" || component == "flink" {
		// The API server defaults StatefulSet claim templates (apiVersion,
		// kind, volumeMode, status) and normalizes generated CRD schemas
		// (Flink). Diff the server-side dry run so those defaults are not
		// reported as drift.
		result["metadata"].(map[string]any)["annotations"].(map[string]string)["argocd.argoproj.io/compare-options"] = "ServerSideDiff=true"
	}
	if component == "postgres" {
		// CloudNativePG's mutating webhook defaults Cluster fields. Argo reads
		// this compare option from the Application, and then diffs the
		// webhook-admitted dry run so those defaults are not reported as drift.
		result["metadata"].(map[string]any)["annotations"].(map[string]string)["argocd.argoproj.io/compare-options"] = "ServerSideDiff=true,IncludeMutationWebhook=true"
		// The CloudNativePG operator injects its self-generated webhook CA at
		// runtime; Git owns every other field of these configurations.
		result["spec"].(map[string]any)["ignoreDifferences"] = []map[string]any{
			{"group": "admissionregistration.k8s.io", "kind": "MutatingWebhookConfiguration", "name": "cnpg-mutating-webhook-configuration", "jqPathExpressions": []string{".webhooks[].clientConfig.caBundle"}},
			{"group": "admissionregistration.k8s.io", "kind": "ValidatingWebhookConfiguration", "name": "cnpg-validating-webhook-configuration", "jqPathExpressions": []string{".webhooks[].clientConfig.caBundle"}},
		}
		policy := result["spec"].(map[string]any)["syncPolicy"].(map[string]any)
		policy["syncOptions"] = append(policy["syncOptions"].([]string), "RespectIgnoreDifferences=true")
	}
	if component == "storage" {
		// Kubernetes' volume binder owns the live claim UID. Argo must not
		// erase or rewrite that binding while reconciling retained static PVs.
		result["spec"].(map[string]any)["ignoreDifferences"] = []map[string]any{
			{"kind": "PersistentVolume", "jsonPointers": []string{"/spec/claimRef"}},
		}
		policy := result["spec"].(map[string]any)["syncPolicy"].(map[string]any)
		policy["syncOptions"] = append(policy["syncOptions"].([]string), "RespectIgnoreDifferences=true")
	}
	return result
}
