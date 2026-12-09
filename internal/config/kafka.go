package config

import "fmt"

// KafkaConfig declares one Bareplane-owned KRaft cluster whose combined
// controller/broker nodes keep their log directories on retained claims.
type KafkaConfig struct {
	Replicas   int `yaml:"replicas"`
	StorageGiB int `yaml:"storageGiB"`
}

const (
	KafkaNamespace   = "data-kafka"
	KafkaClusterName = "bareplane-kafka"
)

func (c Config) validateKafka() []string {
	settings := c.Spec.Kafka
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Storage == nil || c.Spec.Storage.Strategy != "existing-class" {
		problems = append(problems, "spec.kafka requires spec.storage.strategy existing-class: each Kafka node needs a dynamically provisioned claim")
	}
	if settings.Replicas < 1 || settings.Replicas > 3 {
		problems = append(problems, "spec.kafka.replicas must be between 1 and 3")
	}
	if settings.StorageGiB < 1 || settings.StorageGiB > 1024 {
		problems = append(problems, "spec.kafka.storageGiB must be between 1 and 1024")
	}
	return problems
}

func (c Config) RequireKafka() (KafkaConfig, error) {
	if c.Spec.Kafka == nil {
		return KafkaConfig{}, fmt.Errorf("kafka requires spec.kafka with its node count and retained volume size")
	}
	if problems := c.validateKafka(); len(problems) > 0 {
		return KafkaConfig{}, &ValidationError{Problems: problems}
	}
	return *c.Spec.Kafka, nil
}

// MinInSync keeps one replica of headroom for a node loss where the cluster
// has replicas to spare; a single node cannot do better than one.
func (k KafkaConfig) MinInSync() int {
	if k.Replicas >= 3 {
		return 2
	}
	return 1
}
