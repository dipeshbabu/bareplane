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
	ClickHouseVersion = "26.8.59.11"
	ClickHouseImage   = "clickhouse/clickhouse-server:26.8.59.11@sha256:f6360d71faa7a8c738407bc8af6451314ad4768d691624e74371d3de017ec5a6"
	ClickHouseService = "bareplane-clickhouse"
	// The image's clickhouse user and group.
	ClickHouseUID = 101
	// Daily at 02:00 UTC.
	ClickHouseBackupSchedule = "0 2 * * *"
	ClickHouseBackupDisk     = "backups_s3"
)

// ClickHouseBackupQuery backs up every user database to the off-host disk.
// Credentials live in the disk definition, never in query text or logs.
const ClickHouseBackupQuery = "BACKUP ALL EXCEPT DATABASES system, INFORMATION_SCHEMA, information_schema TO Disk('" + ClickHouseBackupDisk + "', 'daily/'||'BAREPLANE_STAMP')"

func ClickHouseDestination(cfg config.Config, settings config.ClickHouseConfig) string {
	return strings.TrimSuffix(settings.Backup.EndpointURL, "/") + "/" + settings.Backup.Bucket + "/" + cfg.Metadata.Name + "/clickhouse/"
}

func renderClickHouse(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireClickHouse()
	if err != nil {
		return err
	}
	storage, err := cfg.RequireStorage()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "clickhouse", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.ClickHouseNamespace
		}
		return value
	}
	openSSL := ""
	if settings.Backup.CASecret != nil {
		openSSL = "  <openSSL>\n    <client>\n      <loadDefaultCAFile>true</loadDefaultCAFile>\n      <caConfig>/etc/clickhouse-server/backup-ca/" +
			settings.Backup.CASecret.Key + "</caConfig>\n      <verificationMode>strict</verificationMode>\n    </client>\n  </openSSL>\n"
	}
	// s3_plain keeps plain object paths, so a backup restores from the bucket
	// alone; from_env injects credentials at server start.
	server := "<clickhouse>\n  <listen_host>0.0.0.0</listen_host>\n  <logger>\n    <console>1</console>\n    <level>information</level>\n  </logger>\n" +
		"  <storage_configuration>\n    <disks>\n      <" + ClickHouseBackupDisk + ">\n        <type>s3_plain</type>\n" +
		"        <endpoint>" + ClickHouseDestination(cfg, settings) + "</endpoint>\n" +
		"        <access_key_id from_env=\"BACKUP_ACCESS_KEY_ID\"/>\n        <secret_access_key from_env=\"BACKUP_SECRET_ACCESS_KEY\"/>\n" +
		"      </" + ClickHouseBackupDisk + ">\n    </disks>\n  </storage_configuration>\n" +
		"  <backups>\n    <allowed_disk>" + ClickHouseBackupDisk + "</allowed_disk>\n  </backups>\n" + openSSL + "</clickhouse>\n"
	users := "<clickhouse>\n  <users>\n    <default>\n      <password from_env=\"BAREPLANE_CLICKHOUSE_PASSWORD\"/>\n" +
		"      <networks>\n        <ip>::/0</ip>\n      </networks>\n      <access_management>1</access_management>\n    </default>\n  </users>\n</clickhouse>\n"
	labels := map[string]string{"app.kubernetes.io/name": "clickhouse"}
	tolerations := []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}}
	podSecurity := map[string]any{"runAsNonRoot": true, "runAsUser": ClickHouseUID, "runAsGroup": ClickHouseUID, "fsGroup": ClickHouseUID,
		"seccompProfile": map[string]string{"type": "RuntimeDefault"}}
	containerSecurity := map[string]any{"readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []string{"ALL"}}}
	secretEnv := func(name, secret, key string) map[string]any {
		return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": secret, "key": key}}}
	}
	volumes := []map[string]any{
		{"name": "configuration", "configMap": map[string]string{"name": "bareplane-clickhouse"}},
		{"name": "logs", "emptyDir": map[string]any{}},
		{"name": "tmp", "emptyDir": map[string]any{}},
	}
	mounts := []map[string]any{
		{"name": "data", "mountPath": "/var/lib/clickhouse"},
		{"name": "configuration", "mountPath": "/etc/clickhouse-server/config.d/bareplane.xml", "subPath": "server.xml", "readOnly": true},
		{"name": "configuration", "mountPath": "/etc/clickhouse-server/users.d/bareplane.xml", "subPath": "users.xml", "readOnly": true},
		{"name": "logs", "mountPath": "/var/log/clickhouse-server"},
		{"name": "tmp", "mountPath": "/tmp"},
	}
	if settings.Backup.CASecret != nil {
		volumes = append(volumes, map[string]any{"name": "backup-ca", "secret": map[string]any{"secretName": settings.Backup.CASecret.Name,
			"items": []map[string]string{{"key": settings.Backup.CASecret.Key, "path": settings.Backup.CASecret.Key}}}})
		mounts = append(mounts, map[string]any{"name": "backup-ca", "mountPath": "/etc/clickhouse-server/backup-ca", "readOnly": true})
	}
	namespace := metadata(config.ClickHouseNamespace, "-30", false)
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted", config.ClickHouseClientLabel: "true"}
	backupScript := "set -eu\nstamp=$(date -u +%Y%m%dT%H%M%SZ)\nexec clickhouse-client --host " + ClickHouseService + " --query \"" +
		strings.ReplaceAll(ClickHouseBackupQuery, "'||'BAREPLANE_STAMP'", "$stamp'") + "\"\n"
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata("bareplane-clickhouse", "-20", true), "data": map[string]string{
			"server.xml": server, "users.xml": users, "backup.sh": backupScript}},
		{"apiVersion": "v1", "kind": "Service", "metadata": metadata(ClickHouseService, "-20", true), "spec": map[string]any{
			"selector": labels, "ports": []map[string]any{{"name": "http", "port": 8123, "targetPort": "http"}, {"name": "native", "port": 9000, "targetPort": "native"}}}},
		{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": metadata("clickhouse-clients", "-20", true), "spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": labels}, "policyTypes": []string{"Ingress"},
			"ingress": []map[string]any{{"from": []map[string]any{{"namespaceSelector": map[string]any{"matchLabels": map[string]string{config.ClickHouseClientLabel: "true"}}}},
				"ports": []map[string]any{{"port": 8123, "protocol": "TCP"}, {"port": 9000, "protocol": "TCP"}}}}}},
		{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": metadata("bareplane-clickhouse", "0", true), "spec": map[string]any{
			"serviceName": ClickHouseService, "replicas": 1, "selector": map[string]any{"matchLabels": labels},
			"persistentVolumeClaimRetentionPolicy": map[string]string{"whenDeleted": "Retain", "whenScaled": "Retain"},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels, "annotations": map[string]string{
					"bareplane.io/configuration": fmt.Sprintf("%x", sha256.Sum256([]byte(server+users)))}},
				"spec": map[string]any{
					"automountServiceAccountToken": false, "enableServiceLinks": false, "securityContext": podSecurity, "tolerations": tolerations,
					"volumes": volumes,
					"containers": []map[string]any{{
						"name": "clickhouse", "image": ClickHouseImage, "imagePullPolicy": "IfNotPresent",
						// Bypass the image entrypoint, which rewrites /etc for
						// its own password variables and would need a writable root.
						"command": []string{"/usr/bin/clickhouse-server", "--config-file=/etc/clickhouse-server/config.xml"},
						"env": []map[string]any{
							secretEnv("BAREPLANE_CLICKHOUSE_PASSWORD", settings.AuthSecret, "password"),
							secretEnv("BACKUP_ACCESS_KEY_ID", settings.Backup.CredentialsSecret, config.PostgresAccessKeyIDKey),
							secretEnv("BACKUP_SECRET_ACCESS_KEY", settings.Backup.CredentialsSecret, config.PostgresSecretAccessKeyKey),
						},
						"ports":           []map[string]any{{"name": "http", "containerPort": 8123}, {"name": "native", "containerPort": 9000}},
						"readinessProbe":  map[string]any{"httpGet": map[string]any{"path": "/ping", "port": "http"}, "periodSeconds": 5},
						"livenessProbe":   map[string]any{"httpGet": map[string]any{"path": "/ping", "port": "http"}, "initialDelaySeconds": 30, "periodSeconds": 10},
						"securityContext": containerSecurity,
						"resources":       map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "512Mi"}, "limits": map[string]string{"memory": "2Gi"}},
						"volumeMounts":    mounts,
					}},
				},
			},
			"volumeClaimTemplates": []map[string]any{{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "data"}, "spec": map[string]any{
				"accessModes": []string{"ReadWriteOnce"}, "storageClassName": storage.ClassName, "volumeMode": "Filesystem",
				"resources": map[string]any{"requests": map[string]string{"storage": fmt.Sprintf("%dGi", settings.StorageGiB)}}}}},
		}},
		{"apiVersion": "batch/v1", "kind": "CronJob", "metadata": metadata("bareplane-clickhouse-backup", "1", true), "spec": map[string]any{
			"schedule": ClickHouseBackupSchedule, "timeZone": "Etc/UTC", "concurrencyPolicy": "Forbid", "successfulJobsHistoryLimit": 3, "failedJobsHistoryLimit": 3,
			"jobTemplate": map[string]any{"spec": map[string]any{"backoffLimit": 1, "activeDeadlineSeconds": 3600, "template": map[string]any{
				"metadata": map[string]any{"labels": map[string]string{"app.kubernetes.io/name": "clickhouse-backup"}},
				"spec": map[string]any{
					"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false,
					"securityContext": podSecurity, "tolerations": tolerations,
					"volumes": []map[string]any{{"name": "configuration", "configMap": map[string]string{"name": "bareplane-clickhouse"}}, {"name": "tmp", "emptyDir": map[string]any{}}},
					"containers": []map[string]any{{
						"name": "backup", "image": ClickHouseImage, "command": []string{"/bin/sh", "/etc/bareplane/backup.sh"},
						// clickhouse-client reads the password from this variable.
						"env":             []map[string]any{secretEnv("CLICKHOUSE_PASSWORD", settings.AuthSecret, "password")},
						"securityContext": containerSecurity,
						"resources":       map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "64Mi"}, "limits": map[string]string{"memory": "256Mi"}},
						"volumeMounts": []map[string]any{{"name": "configuration", "mountPath": "/etc/bareplane/backup.sh", "subPath": "backup.sh", "readOnly": true},
							{"name": "tmp", "mountPath": "/tmp"}},
					}},
				},
			}}},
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
	if strings.Contains(output.String(), "BAREPLANE_STAMP") || strings.Contains(output.String(), "BAREPLANE_CLUSTER") {
		return fmt.Errorf("clickhouse payload contains unresolved public input")
	}
	files["components/clickhouse/resources.yaml"] = output.Bytes()
	return nil
}
