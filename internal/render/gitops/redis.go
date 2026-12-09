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
	ValkeyVersion = "9.2.1"
	ValkeyImage   = "valkey/valkey:9.2.1-alpine@sha256:89a978dab433c98ba6dfcd06cb94a8adb57ccc465306d35e4e03bd3ce5083b66"
	RedisService  = "bareplane-redis"
)

// valkeyConfiguration persists every write to the append-only file (fsync
// once per second; clients needing a durable acknowledgement use WAITAOF)
// and reads the password from the referenced Secret, never from Git.
const valkeyConfiguration = `bind 0.0.0.0
port 6379
protected-mode yes
dir /data
appendonly yes
appendfsync everysec
appenddirname appendonlydir
save ""
maxmemory-policy noeviction
include /etc/valkey/auth/auth.conf
`

func renderRedis(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireRedis()
	if err != nil {
		return err
	}
	storage, err := cfg.RequireStorage()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "redis", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.RedisNamespace
		}
		return value
	}
	labels := map[string]string{"app.kubernetes.io/name": "valkey"}
	namespace := metadata(config.RedisNamespace, "-30", false)
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted", config.RedisClientLabel: "true"}
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-valkey", "-20", true), "data": map[string]string{"valkey.conf": valkeyConfiguration}},
		{"apiVersion": "v1", "kind": "Service", "metadata": metadata(RedisService, "-20", true), "spec": map[string]any{
			"selector": labels, "ports": []map[string]any{{"name": "redis", "port": 6379, "targetPort": "redis"}}}},
		{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": metadata("redis-clients", "-20", true), "spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": labels}, "policyTypes": []string{"Ingress"},
			"ingress": []map[string]any{{"from": []map[string]any{{"namespaceSelector": map[string]any{"matchLabels": map[string]string{config.RedisClientLabel: "true"}}}},
				"ports": []map[string]any{{"port": 6379, "protocol": "TCP"}}}}}},
		{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": metadata("bareplane-valkey", "0", true), "spec": map[string]any{
			"serviceName": RedisService, "replicas": 1, "selector": map[string]any{"matchLabels": labels},
			// Deleting or scaling the StatefulSet never deletes the data claim.
			"persistentVolumeClaimRetentionPolicy": map[string]string{"whenDeleted": "Retain", "whenScaled": "Retain"},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels, "annotations": map[string]string{
					"bareplane.io/configuration": fmt.Sprintf("%x", sha256.Sum256([]byte(valkeyConfiguration)))}},
				"spec": map[string]any{
					"automountServiceAccountToken": false, "enableServiceLinks": false,
					"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 999, "runAsGroup": 1000, "fsGroup": 1000,
						"seccompProfile": map[string]string{"type": "RuntimeDefault"}},
					"tolerations": []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}},
					"volumes": []map[string]any{
						{"name": "configuration", "configMap": map[string]string{"name": "bareplane-valkey"}},
						{"name": "auth", "secret": map[string]any{"secretName": settings.AuthSecret, "items": []map[string]string{{"key": "auth.conf", "path": "auth.conf"}}}},
						{"name": "tmp", "emptyDir": map[string]any{}},
					},
					"containers": []map[string]any{{
						"name": "valkey", "image": ValkeyImage, "imagePullPolicy": "IfNotPresent",
						"command":         []string{"valkey-server", "/etc/valkey/valkey.conf"},
						"ports":           []map[string]any{{"name": "redis", "containerPort": 6379}},
						"readinessProbe":  map[string]any{"tcpSocket": map[string]any{"port": "redis"}, "periodSeconds": 5},
						"livenessProbe":   map[string]any{"tcpSocket": map[string]any{"port": "redis"}, "initialDelaySeconds": 20, "periodSeconds": 10},
						"securityContext": map[string]any{"readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}},
						"resources":       map[string]any{"requests": map[string]string{"cpu": "50m", "memory": "128Mi"}, "limits": map[string]string{"memory": "512Mi"}},
						"volumeMounts": []map[string]any{
							{"name": "data", "mountPath": "/data"},
							{"name": "configuration", "mountPath": "/etc/valkey/valkey.conf", "subPath": "valkey.conf", "readOnly": true},
							{"name": "auth", "mountPath": "/etc/valkey/auth", "readOnly": true},
							{"name": "tmp", "mountPath": "/tmp"},
						},
					}},
				},
			},
			"volumeClaimTemplates": []map[string]any{{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "data"}, "spec": map[string]any{
				"accessModes": []string{"ReadWriteOnce"}, "storageClassName": storage.ClassName, "volumeMode": "Filesystem",
				"resources": map[string]any{"requests": map[string]string{"storage": fmt.Sprintf("%dGi", settings.StorageGiB)}}}}},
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
		return fmt.Errorf("redis payload contains unresolved public input")
	}
	files["components/redis/resources.yaml"] = output.Bytes()
	return nil
}
