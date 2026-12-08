package gitops

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	CloudNativePGVersion = "1.30.2"
	BarmanPluginVersion  = "0.16.0"
	BarmanPluginName     = "barman-cloud.cloudnative-pg.io"
	PostgresImage        = "ghcr.io/cloudnative-pg/postgresql:18.7-minimal-trixie@sha256:549fb90bb0f5ec531b2e26fb3181f94f616e57d3e9661437522f0532860672c9"
	PostgresObjectStore  = "bareplane-postgres-backup"
	// Six-field CloudNativePG cron: daily at 03:00 UTC, plus one immediate
	// backup when the schedule is first created.
	PostgresBackupSchedule = "0 0 3 * * *"
)

// PostgresDestination keeps each Bareplane cluster in its own prefix so a
// shared bucket cannot mix WAL timelines from different clusters.
func PostgresDestination(cfg config.Config, settings config.PostgresConfig) string {
	return "s3://" + settings.Backup.Bucket + "/" + cfg.Metadata.Name + "/"
}

func renderPostgres(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequirePostgres()
	if err != nil {
		return err
	}
	storage, err := cfg.RequireStorage()
	if err != nil {
		return err
	}
	metadata := func(name, wave string, namespaced bool) map[string]any {
		value := map[string]any{"name": name, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "postgres", "argocd.argoproj.io/sync-wave": wave,
		}}
		if namespaced {
			value["namespace"] = config.PostgresNamespace
		}
		return value
	}
	clusterMetadata := metadata(config.PostgresClusterName, "0", true)
	// The operator's mutating webhook fills defaulted Cluster fields. Diff the
	// webhook-admitted dry run, not the raw Git object, so defaults are not drift.
	clusterMetadata["annotations"].(map[string]string)["argocd.argoproj.io/compare-options"] = "ServerSideDiff=true,IncludeMutationWebhook=true"
	namespace := metadata(config.PostgresNamespace, "-30", false)
	namespace["labels"] = map[string]string{"pod-security.kubernetes.io/enforce": "restricted"}
	s3 := map[string]any{
		"accessKeyId":     map[string]string{"name": settings.Backup.CredentialsSecret, "key": config.PostgresAccessKeyIDKey},
		"secretAccessKey": map[string]string{"name": settings.Backup.CredentialsSecret, "key": config.PostgresSecretAccessKeyKey},
	}
	configuration := map[string]any{
		"destinationPath": PostgresDestination(cfg, settings),
		"endpointURL":     strings.TrimSuffix(settings.Backup.EndpointURL, "/"),
		"s3Credentials":   s3,
		"wal":             map[string]any{"compression": "gzip", "maxParallel": 2},
		"data":            map[string]any{"compression": "gzip", "jobs": 2},
	}
	if settings.Backup.CASecret != nil {
		configuration["endpointCA"] = map[string]string{"name": settings.Backup.CASecret.Name, "key": settings.Backup.CASecret.Key}
	}
	objects := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": namespace},
		{"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore", "metadata": metadata(PostgresObjectStore, "0", true),
			"spec": map[string]any{"retentionPolicy": fmt.Sprintf("%dd", settings.Backup.RetentionDays), "configuration": configuration}},
		{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "metadata": clusterMetadata,
			"spec": map[string]any{
				"instances": settings.Instances, "imageName": PostgresImage, "primaryUpdateStrategy": "unsupervised",
				"storage": map[string]any{"size": fmt.Sprintf("%dGi", settings.StorageGiB), "storageClass": storage.ClassName},
				"plugins": []map[string]any{{"name": BarmanPluginName, "isWALArchiver": true,
					"parameters": map[string]string{"barmanObjectName": PostgresObjectStore}}},
				"affinity":  map[string]any{"tolerations": []map[string]string{{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}}},
				"resources": map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "256Mi"}, "limits": map[string]string{"memory": "1Gi"}},
			}},
		{"apiVersion": "postgresql.cnpg.io/v1", "kind": "ScheduledBackup", "metadata": metadata(config.PostgresClusterName+"-daily", "1", true),
			"spec": map[string]any{"schedule": PostgresBackupSchedule, "immediate": true, "backupOwnerReference": "self",
				"cluster": map[string]string{"name": config.PostgresClusterName}, "method": "plugin",
				"pluginConfiguration": map[string]string{"name": BarmanPluginName}}},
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
		return fmt.Errorf("postgres payload contains unresolved public input")
	}
	files["components/postgres/cluster.yaml"] = output.Bytes()
	return nil
}
