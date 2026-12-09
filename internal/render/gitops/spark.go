package gitops

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	SparkVersion = "4.3.0"
	SparkImage   = "apache/spark:4.3.0-scala2.13-java21-python3-ubuntu@sha256:3dedc5c8665a6f472e2f0a3a828207a79a30785090ef325d3af219cb90a73d63"
	// The image's spark user; restricted pods must name a non-root identity.
	SparkUID          = 185
	SparkDefaultsPath = "/opt/bareplane/spark"
)

// sparkPodTemplate is merged by Spark into every driver and executor pod, so
// application pods satisfy the namespace's restricted Pod Security level.
func sparkPodTemplate(automount bool) (string, error) {
	template := map[string]any{"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{
		"automountServiceAccountToken": automount,
		"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": SparkUID, "runAsGroup": SparkUID, "fsGroup": SparkUID,
			"seccompProfile": map[string]string{"type": "RuntimeDefault"}},
		"tolerations": []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}},
		"containers": []map[string]any{{"name": "spark",
			"securityContext": map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}}},
	}}
	data, err := yaml.Marshal(template)
	return string(data), err
}

func renderSpark(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireSpark()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "spark", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.SparkNamespace
		}
		return value
	}
	driverTemplate, err := sparkPodTemplate(true)
	if err != nil {
		return err
	}
	executorTemplate, err := sparkPodTemplate(false)
	if err != nil {
		return err
	}
	defaults := strings.Join([]string{
		"spark.master k8s://https://kubernetes.default.svc",
		"spark.submit.deployMode cluster",
		"spark.kubernetes.namespace " + config.SparkNamespace,
		"spark.kubernetes.container.image " + SparkImage,
		"spark.kubernetes.authenticate.driver.serviceAccountName spark-driver",
		"spark.kubernetes.driver.podTemplateFile " + SparkDefaultsPath + "/driver-template.yaml",
		"spark.kubernetes.executor.podTemplateFile " + SparkDefaultsPath + "/executor-template.yaml",
		"spark.kubernetes.driver.podTemplateContainerName spark",
		"spark.kubernetes.executor.podTemplateContainerName spark",
		"spark.kubernetes.submission.waitAppCompletion true",
		"spark.kubernetes.executor.deleteOnTermination true",
	}, "\n") + "\n"
	namespace := metadata(config.SparkNamespace, "-30", false)
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted"}
	// The submitter creates the driver; the driver creates and cleans up its
	// executors and their per-application services, config maps and claims.
	rules := []map[string]any{
		{"apiGroups": []string{""}, "resources": []string{"pods"}, "verbs": []string{"create", "get", "list", "watch", "patch", "delete", "deletecollection"}},
		{"apiGroups": []string{""}, "resources": []string{"pods/log"}, "verbs": []string{"get"}},
		{"apiGroups": []string{""}, "resources": []string{"services", "configmaps", "persistentvolumeclaims"},
			"verbs": []string{"create", "get", "list", "watch", "patch", "delete", "deletecollection"}},
		// Spark 4.3 isolates each driver with its own NetworkPolicy, applied by
		// the submitter and removed with the application.
		{"apiGroups": []string{"networking.k8s.io"}, "resources": []string{"networkpolicies"},
			"verbs": []string{"create", "get", "list", "watch", "patch", "delete", "deletecollection"}},
	}
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "v1", "kind": "ResourceQuota", "metadata": metadata("spark-applications", "-20", true), "spec": map[string]any{"hard": map[string]string{
			"requests.cpu": fmt.Sprint(settings.Quota.CPU), "requests.memory": fmt.Sprintf("%dGi", settings.Quota.MemoryGiB),
			"limits.memory": fmt.Sprintf("%dGi", settings.Quota.MemoryGiB), "pods": "64"}}},
		// Defaults let quota-bound pods omit explicit values (spark-submit sets
		// memory but not every CPU limit or request on helper containers).
		{"apiVersion": "v1", "kind": "LimitRange", "metadata": metadata("spark-defaults", "-20", true), "spec": map[string]any{"limits": []map[string]any{{
			"type": "Container", "defaultRequest": map[string]string{"cpu": "250m", "memory": "512Mi"}, "default": map[string]string{"memory": "1Gi"}}}}},
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata("spark-submit", "-20", true), "automountServiceAccountToken": false},
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata("spark-driver", "-20", true), "automountServiceAccountToken": false},
		{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": metadata("spark-applications", "-20", true), "rules": rules},
		{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": metadata("spark-applications", "-20", true),
			"roleRef": map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "spark-applications"},
			"subjects": []map[string]string{{"kind": "ServiceAccount", "name": "spark-submit", "namespace": config.SparkNamespace},
				{"kind": "ServiceAccount", "name": "spark-driver", "namespace": config.SparkNamespace}}},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-spark-defaults", "-20", true), "data": map[string]string{
			"spark-defaults.conf": defaults, "driver-template.yaml": driverTemplate, "executor-template.yaml": executorTemplate}},
	}
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	for _, obj := range objects {
		if err := encoder.Encode(obj); err != nil {
			return err
		}
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if strings.Contains(output.String(), "BAREPLANE_") {
		return fmt.Errorf("spark payload contains unresolved public input")
	}
	files["components/spark/resources.yaml"] = output.Bytes()
	return nil
}
