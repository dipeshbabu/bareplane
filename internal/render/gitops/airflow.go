package gitops

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	AirflowVersion = "3.4.0"
	AirflowImage   = "apache/airflow:3.4.0-python3.12@sha256:818f94affc5bd7ce0be0cc04f2ace09aa8382e65190a73a08881229ff32700cb"
	AirflowAPI     = "bareplane-airflow-api"
	// The image's airflow user; the image keeps group 0 for OpenShift-style
	// arbitrary UIDs, which restricted Pod Security permits.
	AirflowUID = 50000
)

func renderAirflow(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireAirflow()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "airflow", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.AirflowNamespace
		}
		return value
	}
	secret := func(name, key string) map[string]any {
		return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": settings.RuntimeSecret, "key": key}}}
	}
	plain := func(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }
	environment := []map[string]any{
		plain("AIRFLOW__CORE__EXECUTOR", "LocalExecutor"),
		plain("AIRFLOW__CORE__LOAD_EXAMPLES", "False"),
		// A ConfigMap volume holds timestamped ..data symlinks that Airflow's
		// walker rejects as a loop; its ..data entry is the current atomic
		// snapshot, contains only regular files and is swapped on update.
		plain("AIRFLOW__CORE__DAGS_FOLDER", "/opt/airflow/dag-source/..data"),
		plain("AIRFLOW__CORE__AUTH_MANAGER", "airflow.providers.fab.auth_manager.fab_auth_manager.FabAuthManager"),
		plain("AIRFLOW__CORE__EXECUTION_API_SERVER_URL", "http://"+AirflowAPI+"."+config.AirflowNamespace+".svc:8080/execution/"),
		plain("AIRFLOW__LOGGING__BASE_LOG_FOLDER", "/opt/airflow/logs"),
		secret("AIRFLOW__DATABASE__SQL_ALCHEMY_CONN", "connection"),
		secret("AIRFLOW__CORE__FERNET_KEY", "fernet-key"),
		secret("AIRFLOW__API_AUTH__JWT_SECRET", "jwt-secret"),
		secret("AIRFLOW__API__SECRET_KEY", "api-secret-key"),
	}
	podSecurity := map[string]any{"runAsNonRoot": true, "runAsUser": AirflowUID, "runAsGroup": 0, "fsGroup": 0,
		"seccompProfile": map[string]string{"type": "RuntimeDefault"}}
	containerSecurity := map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	tolerations := []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}}
	volumes := []map[string]any{
		// User-managed DAG files: optional so Airflow starts before any exist.
		{"name": "dags", "configMap": map[string]any{"name": "airflow-dags", "optional": true}},
		{"name": "logs", "emptyDir": map[string]any{}},
	}
	mounts := []map[string]any{{"name": "dags", "mountPath": "/opt/airflow/dag-source", "readOnly": true}, {"name": "logs", "mountPath": "/opt/airflow/logs"}}
	deployment := func(role, memory string, args []string, probe map[string]any) map[string]any {
		name := "bareplane-airflow-" + role
		labels := map[string]string{"app.kubernetes.io/name": "airflow", "app.kubernetes.io/component": role}
		container := map[string]any{"name": role, "image": AirflowImage, "imagePullPolicy": "IfNotPresent", "args": args, "env": environment,
			"volumeMounts": mounts, "securityContext": containerSecurity,
			"resources": map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "384Mi"}, "limits": map[string]string{"memory": memory}}}
		if probe != nil {
			container["ports"] = []map[string]any{{"name": "http", "containerPort": 8080}}
			container["readinessProbe"] = probe
		}
		return map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata(name, "0", true), "spec": map[string]any{
			"replicas": 1, "strategy": map[string]string{"type": "Recreate"}, "selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{"metadata": map[string]any{"labels": labels}, "spec": map[string]any{
				"automountServiceAccountToken": false, "enableServiceLinks": false, "securityContext": podSecurity,
				"tolerations": tolerations, "volumes": volumes, "containers": []map[string]any{container}}},
		}}
	}
	// Idempotent schema migration and admin bootstrap. As a Sync hook it runs
	// on every reconciliation before the workloads at wave 0.
	migrate := strings.Join([]string{
		"set -eu",
		"airflow db migrate",
		"airflow fab-db migrate",
		"if ! airflow users list --output json | python3 -c 'import json, os, sys; sys.exit(0 if any(u[\"username\"] == os.environ[\"ADMIN_USERNAME\"] for u in json.load(sys.stdin)) else 1)'; then",
		"  airflow users create --username \"$ADMIN_USERNAME\" --password \"$ADMIN_PASSWORD\" --firstname Bareplane --lastname Admin --role Admin --email admin@bareplane.invalid",
		"fi",
	}, "\n")
	migrationMetadata := metadata("bareplane-airflow-migrate", "-5", true)
	migrationAnnotations := migrationMetadata["annotations"].(map[string]string)
	migrationAnnotations["argocd.argoproj.io/hook"] = "Sync"
	migrationAnnotations["argocd.argoproj.io/hook-delete-policy"] = "BeforeHookCreation"
	namespace := metadata(config.AirflowNamespace, "-30", false)
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted", config.AirflowClientLabel: "true"}
	health := map[string]any{"httpGet": map[string]any{"path": "/api/v2/monitor/health", "port": "http"}, "initialDelaySeconds": 15, "periodSeconds": 10, "failureThreshold": 12}
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "batch/v1", "kind": "Job", "metadata": migrationMetadata, "spec": map[string]any{
			"backoffLimit": 2, "activeDeadlineSeconds": 900, "template": map[string]any{"spec": map[string]any{
				"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false, "securityContext": podSecurity,
				"tolerations": tolerations, "containers": []map[string]any{{
					"name": "migrate", "image": AirflowImage, "args": []string{"bash", "-c", migrate},
					"env":             append(append([]map[string]any{}, environment...), secret("ADMIN_USERNAME", "admin-username"), secret("ADMIN_PASSWORD", "admin-password")),
					"securityContext": containerSecurity,
					"resources":       map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "384Mi"}, "limits": map[string]string{"memory": "1Gi"}},
				}}}}}},
		{"apiVersion": "v1", "kind": "Service", "metadata": metadata(AirflowAPI, "-20", true), "spec": map[string]any{
			"selector": map[string]string{"app.kubernetes.io/name": "airflow", "app.kubernetes.io/component": "api-server"},
			"ports":    []map[string]any{{"name": "http", "port": 8080, "targetPort": "http"}}}},
		// The API also serves the execution API that task processes call; only
		// opted-in namespaces (including data-airflow itself) may reach it.
		{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": metadata("airflow-clients", "-20", true), "spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": map[string]string{"app.kubernetes.io/name": "airflow"}}, "policyTypes": []string{"Ingress"},
			"ingress": []map[string]any{{"from": []map[string]any{{"namespaceSelector": map[string]any{"matchLabels": map[string]string{config.AirflowClientLabel: "true"}}}},
				"ports": []map[string]any{{"port": 8080, "protocol": "TCP"}, {"port": 8793, "protocol": "TCP"}}}}}},
		deployment("api-server", "1Gi", []string{"api-server"}, health),
		deployment("scheduler", "1536Mi", []string{"scheduler"}, nil),
		deployment("dag-processor", "1Gi", []string{"dag-processor"}, nil),
		deployment("triggerer", "768Mi", []string{"triggerer"}, nil),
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
		return fmt.Errorf("airflow payload contains unresolved public input")
	}
	files["components/airflow/resources.yaml"] = output.Bytes()
	return nil
}
