package gitops

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	StrimziVersion = "1.3.1"
	KafkaVersion   = "4.3.2"
	KafkaNodePool  = "combined"
)

func renderKafka(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireKafka()
	if err != nil {
		return err
	}
	storage, err := cfg.RequireStorage()
	if err != nil {
		return err
	}
	metadata := func(name, wave string) map[string]any {
		return map[string]any{"name": name, "namespace": config.KafkaNamespace, "annotations": map[string]string{
			"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "kafka", "argocd.argoproj.io/sync-wave": wave,
		}}
	}
	pool := metadata(KafkaNodePool, "0")
	pool["labels"] = map[string]string{"strimzi.io/cluster": config.KafkaClusterName}
	replication := settings.Replicas
	objects := []map[string]any{
		{"apiVersion": "kafka.strimzi.io/v1", "kind": "KafkaNodePool", "metadata": pool, "spec": map[string]any{
			"replicas": settings.Replicas, "roles": []string{"controller", "broker"},
			"storage": map[string]any{"type": "jbod", "volumes": []map[string]any{{
				"id": 0, "type": "persistent-claim", "size": fmt.Sprintf("%dGi", settings.StorageGiB), "class": storage.ClassName,
				"deleteClaim": false, "kraftMetadata": "shared",
			}}},
			"resources": map[string]any{"requests": map[string]string{"cpu": "200m", "memory": "1Gi"}, "limits": map[string]string{"memory": "2Gi"}},
			"template": map[string]any{"pod": map[string]any{"tolerations": []map[string]string{
				{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}}}},
		}},
		{"apiVersion": "kafka.strimzi.io/v1", "kind": "Kafka", "metadata": metadata(config.KafkaClusterName, "1"), "spec": map[string]any{
			"kafka": map[string]any{
				"version":   KafkaVersion,
				"listeners": []map[string]any{{"name": "tls", "port": 9093, "type": "internal", "tls": true}},
				"config": map[string]any{
					"default.replication.factor": replication, "min.insync.replicas": settings.MinInSync(),
					"offsets.topic.replication.factor": replication, "transaction.state.log.replication.factor": replication,
					"transaction.state.log.min.isr": settings.MinInSync(), "auto.create.topics.enable": false,
				},
			},
			"entityOperator": map[string]any{
				"topicOperator": map[string]any{"resources": map[string]any{"requests": map[string]string{"cpu": "50m", "memory": "256Mi"}, "limits": map[string]string{"memory": "512Mi"}}},
				"userOperator":  map[string]any{"resources": map[string]any{"requests": map[string]string{"cpu": "50m", "memory": "256Mi"}, "limits": map[string]string{"memory": "512Mi"}}},
				"template": map[string]any{"pod": map[string]any{"tolerations": []map[string]string{
					{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists", "effect": "NoSchedule"}}}},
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
		return fmt.Errorf("kafka payload contains unresolved public input")
	}
	files["components/kafka/cluster.yaml"] = output.Bytes()
	return nil
}
