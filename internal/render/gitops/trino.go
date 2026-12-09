package gitops

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	TrinoVersion = "484"
	TrinoImage   = "trinodb/trino:484@sha256:0d22d9d4333a49dbb3194118d9a14e6726ed90f7eb76afdfe883df90a8b6ece1"
	TrinoService = "bareplane-trino"
)

func trinoProperties(values [][2]string) string {
	var builder strings.Builder
	for _, value := range values {
		builder.WriteString(value[0] + "=" + value[1] + "\n")
	}
	return builder.String()
}

func renderTrino(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireTrino()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "trino", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.TrinoNamespace
		}
		return value
	}
	discovery := "http://" + TrinoService + "." + config.TrinoNamespace + ".svc:8080"
	coordinator := trinoProperties([][2]string{{"coordinator", "true"}, {"node-scheduler.include-coordinator", strconv.FormatBool(settings.Workers == 0)},
		{"http-server.http.port", "8080"}, {"discovery.uri", discovery}})
	worker := trinoProperties([][2]string{{"coordinator", "false"}, {"http-server.http.port", "8080"}, {"discovery.uri", discovery}})
	node := trinoProperties([][2]string{{"node.environment", "bareplane"}, {"node.data-dir", "/data/trino"}, {"plugin.dir", "/usr/lib/trino/plugin"}})
	catalogs := map[string]string{
		"tpch.properties": trinoProperties([][2]string{{"connector.name", "tpch"}}),
		"postgresql.properties": trinoProperties([][2]string{{"connector.name", "postgresql"},
			{"connection-url", "jdbc:postgresql://" + config.PostgresClusterName + "-rw." + config.PostgresNamespace + ".svc:5432/app"},
			{"connection-user", "${ENV:POSTGRES_USER}"}, {"connection-password", "${ENV:POSTGRES_PASSWORD}"}}),
	}
	// Restart pods when their mounted configuration changes.
	checksum := func(parts ...string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
	}
	catalogText := catalogs["postgresql.properties"] + "\x00" + catalogs["tpch.properties"]
	deployment := func(role string, replicas int, configMap, digest string) map[string]any {
		name := TrinoService + "-" + role
		labels := map[string]string{"app.kubernetes.io/name": "trino", "app.kubernetes.io/component": role}
		return map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata(name, "0", true), "spec": map[string]any{
			"replicas": replicas, "selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels, "annotations": map[string]string{"bareplane.io/configuration": digest}},
				"spec": map[string]any{
					"automountServiceAccountToken": false, "enableServiceLinks": false,
					"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000,
						"seccompProfile": map[string]string{"type": "RuntimeDefault"}},
					"tolerations": []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}},
					"volumes": []map[string]any{
						{"name": "configuration", "configMap": map[string]string{"name": configMap}},
						{"name": "catalog", "configMap": map[string]string{"name": "bareplane-trino-catalog"}},
						{"name": "data", "emptyDir": map[string]any{}},
					},
					"containers": []map[string]any{{
						"name": "trino", "image": TrinoImage, "imagePullPolicy": "IfNotPresent",
						"ports": []map[string]any{{"name": "http", "containerPort": 8080}},
						"env": []map[string]any{
							{"name": "POSTGRES_USER", "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": settings.PostgresCredentialsSecret, "key": "username"}}},
							{"name": "POSTGRES_PASSWORD", "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": settings.PostgresCredentialsSecret, "key": "password"}}},
						},
						"volumeMounts": []map[string]any{
							{"name": "configuration", "mountPath": "/etc/trino/config.properties", "subPath": "config.properties", "readOnly": true},
							{"name": "configuration", "mountPath": "/etc/trino/node.properties", "subPath": "node.properties", "readOnly": true},
							{"name": "catalog", "mountPath": "/etc/trino/catalog", "readOnly": true},
							{"name": "data", "mountPath": "/data/trino"},
						},
						// /v1/info answers while Trino is still initializing; the image's
						// health check passes only once the server reports starting=false.
						"readinessProbe": map[string]any{"exec": map[string]any{"command": []string{"/usr/lib/trino/bin/health-check"}},
							"initialDelaySeconds": 10, "periodSeconds": 5, "timeoutSeconds": 5},
						"livenessProbe":   map[string]any{"httpGet": map[string]any{"path": "/v1/info", "port": "http"}, "initialDelaySeconds": 60, "periodSeconds": 20, "failureThreshold": 6},
						"securityContext": map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}},
						"resources":       map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "1Gi"}, "limits": map[string]string{"memory": "2Gi"}},
					}},
				},
			},
		}}
	}
	namespace := metadata(config.TrinoNamespace, "-30", false)
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted", config.TrinoClientLabel: "true"}
	coordinatorLabels := map[string]string{"app.kubernetes.io/name": "trino", "app.kubernetes.io/component": "coordinator"}
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-trino-coordinator", "-20", true),
			"data": map[string]string{"config.properties": coordinator, "node.properties": node}},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-trino-worker", "-20", true),
			"data": map[string]string{"config.properties": worker, "node.properties": node}},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-trino-catalog", "-20", true), "data": catalogs},
		{"apiVersion": "v1", "kind": "Service", "metadata": metadata(TrinoService, "-20", true), "spec": map[string]any{
			"selector": coordinatorLabels, "ports": []map[string]any{{"name": "http", "port": 8080, "targetPort": "http"}}}},
		// Only namespaces that opt in with the client label reach Trino; its
		// HTTP endpoint has no authentication of its own.
		{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": metadata("trino-clients", "-20", true), "spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": map[string]string{"app.kubernetes.io/name": "trino"}}, "policyTypes": []string{"Ingress"},
			"ingress": []map[string]any{{"from": []map[string]any{{"namespaceSelector": map[string]any{"matchLabels": map[string]string{config.TrinoClientLabel: "true"}}}},
				"ports": []map[string]any{{"port": 8080, "protocol": "TCP"}}}}}},
		deployment("coordinator", 1, "bareplane-trino-coordinator", checksum(coordinator, node, catalogText)),
	}
	if settings.Workers > 0 {
		objects = append(objects, deployment("worker", settings.Workers, "bareplane-trino-worker", checksum(worker, node, catalogText)))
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
		return fmt.Errorf("trino payload contains unresolved public input")
	}
	files["components/trino/resources.yaml"] = output.Bytes()
	return nil
}
