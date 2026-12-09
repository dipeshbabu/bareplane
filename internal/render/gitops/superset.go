package gitops

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	SupersetVersion = "6.1.0"
	SupersetService = "bareplane-superset"
	// The image's superset user (first user created in the Debian base).
	SupersetUID = 1000
)

// supersetConfiguration reads every secret from the environment, so the
// rendered file holds no credential.
const supersetConfiguration = `import os

SECRET_KEY = os.environ["SUPERSET_SECRET_KEY"]
SQLALCHEMY_DATABASE_URI = os.environ["SUPERSET_DATABASE_URI"]
SQLALCHEMY_TRACK_MODIFICATIONS = False
CACHE_CONFIG = {"CACHE_TYPE": "SimpleCache", "CACHE_DEFAULT_TIMEOUT": 300}
DATA_CACHE_CONFIG = CACHE_CONFIG
WTF_CSRF_ENABLED = True
TALISMAN_ENABLED = False
PREVENT_UNSAFE_DB_CONNECTIONS = True
FEATURE_FLAGS = {"ENABLE_TEMPLATE_PROCESSING": False}
`

func renderSuperset(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireSuperset()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "superset", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.SupersetNamespace
		}
		return value
	}
	secret := func(name, key string) map[string]any {
		return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": settings.RuntimeSecret, "key": key}}}
	}
	environment := []map[string]any{secret("SUPERSET_SECRET_KEY", "secret-key"), secret("SUPERSET_DATABASE_URI", "database-uri")}
	podSecurity := map[string]any{"runAsNonRoot": true, "runAsUser": SupersetUID, "runAsGroup": SupersetUID, "fsGroup": SupersetUID,
		"seccompProfile": map[string]string{"type": "RuntimeDefault"}}
	containerSecurity := map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	tolerations := []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}}
	volumes := []map[string]any{{"name": "configuration", "configMap": map[string]string{"name": "bareplane-superset"}}, {"name": "home", "emptyDir": map[string]any{}}}
	mounts := []map[string]any{{"name": "configuration", "mountPath": "/app/pythonpath/superset_config.py", "subPath": "superset_config.py", "readOnly": true},
		{"name": "home", "mountPath": "/app/superset_home"}}
	// Idempotent schema migration, admin bootstrap and role sync before the
	// web workload rolls out.
	initialise := strings.Join([]string{
		"set -eu",
		"superset db upgrade",
		"superset fab create-admin --username \"$ADMIN_USERNAME\" --password \"$ADMIN_PASSWORD\" --firstname Bareplane --lastname Admin --email admin@bareplane.invalid",
		"superset init",
	}, "\n")
	hook := metadata("bareplane-superset-init", "-5", true)
	hook["annotations"].(map[string]string)["argocd.argoproj.io/hook"] = "Sync"
	hook["annotations"].(map[string]string)["argocd.argoproj.io/hook-delete-policy"] = "BeforeHookCreation"
	labels := map[string]string{"app.kubernetes.io/name": "superset"}
	namespace := metadata(config.SupersetNamespace, "-30", false)
	// The Trino client label lets Superset reach Trino's isolated endpoint.
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted", config.SupersetClientLabel: "true", config.TrinoClientLabel: "true"}
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-superset", "-20", true), "data": map[string]string{"superset_config.py": supersetConfiguration}},
		{"apiVersion": "batch/v1", "kind": "Job", "metadata": hook, "spec": map[string]any{
			"backoffLimit": 2, "activeDeadlineSeconds": 900, "template": map[string]any{"spec": map[string]any{
				"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
				"securityContext": podSecurity, "tolerations": tolerations, "volumes": volumes,
				"containers": []map[string]any{{
					"name": "init", "image": settings.Image, "command": []string{"/bin/bash", "-c", initialise},
					"env":          append(append([]map[string]any{}, environment...), secret("ADMIN_USERNAME", "admin-username"), secret("ADMIN_PASSWORD", "admin-password")),
					"volumeMounts": mounts, "securityContext": containerSecurity,
					"resources": map[string]any{"requests": map[string]string{"cpu": "50m", "memory": "512Mi"}, "limits": map[string]string{"memory": "1Gi"}},
				}}}}}},
		{"apiVersion": "v1", "kind": "Service", "metadata": metadata(SupersetService, "-20", true), "spec": map[string]any{
			"selector": labels, "ports": []map[string]any{{"name": "http", "port": 8088, "targetPort": "http"}}}},
		{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": metadata("superset-clients", "-20", true), "spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": labels}, "policyTypes": []string{"Ingress"},
			"ingress": []map[string]any{{"from": []map[string]any{{"namespaceSelector": map[string]any{"matchLabels": map[string]string{config.SupersetClientLabel: "true"}}}},
				"ports": []map[string]any{{"port": 8088, "protocol": "TCP"}}}}}},
		{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata("bareplane-superset", "0", true), "spec": map[string]any{
			"replicas": 1, "selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels, "annotations": map[string]string{
					"bareplane.io/configuration": fmt.Sprintf("%x", sha256.Sum256([]byte(supersetConfiguration)))}},
				"spec": map[string]any{
					"automountServiceAccountToken": false, "enableServiceLinks": false, "securityContext": podSecurity, "tolerations": tolerations,
					"volumes": volumes,
					"containers": []map[string]any{{
						"name": "superset", "image": settings.Image, "imagePullPolicy": "IfNotPresent", "env": environment,
						"ports":           []map[string]any{{"name": "http", "containerPort": 8088}},
						"readinessProbe":  map[string]any{"httpGet": map[string]any{"path": "/health", "port": "http"}, "initialDelaySeconds": 15, "periodSeconds": 10},
						"livenessProbe":   map[string]any{"httpGet": map[string]any{"path": "/health", "port": "http"}, "initialDelaySeconds": 60, "periodSeconds": 20, "failureThreshold": 6},
						"securityContext": containerSecurity, "volumeMounts": mounts,
						"resources": map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "768Mi"}, "limits": map[string]string{"memory": "2Gi"}},
					}},
				},
			},
		}},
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
		return fmt.Errorf("superset payload contains unresolved public input")
	}
	files["components/superset/resources.yaml"] = output.Bytes()
	return nil
}
