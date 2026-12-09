package config

import "fmt"

// SparkConfig bounds the shared Spark namespace. Applications are submitted
// natively (spark-submit in cluster mode); the quota caps every driver,
// executor and submitter pod together.
type SparkConfig struct {
	Quota SparkQuota `yaml:"quota"`
}

type SparkQuota struct {
	CPU       int `yaml:"cpu"`
	MemoryGiB int `yaml:"memoryGiB"`
}

const SparkNamespace = "data-spark"

func (c Config) validateSpark() []string {
	settings := c.Spec.Spark
	if settings == nil {
		return nil
	}
	var problems []string
	if settings.Quota.CPU < 1 || settings.Quota.CPU > 256 {
		problems = append(problems, "spec.spark.quota.cpu must be between 1 and 256")
	}
	if settings.Quota.MemoryGiB < 2 || settings.Quota.MemoryGiB > 1024 {
		problems = append(problems, "spec.spark.quota.memoryGiB must be between 2 and 1024")
	}
	return problems
}

func (c Config) RequireSpark() (SparkConfig, error) {
	if c.Spec.Spark == nil {
		return SparkConfig{}, fmt.Errorf("spark requires spec.spark with its namespace quota")
	}
	if problems := c.validateSpark(); len(problems) > 0 {
		return SparkConfig{}, &ValidationError{Problems: problems}
	}
	return *c.Spec.Spark, nil
}
