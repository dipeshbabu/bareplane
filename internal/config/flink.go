package config

import "fmt"

// FlinkConfig declares the Flink Kubernetes Operator and the off-host bucket
// where every Flink job in FlinkNamespace keeps its checkpoints and
// savepoints. CredentialsSecret holds ACCESS_KEY_ID and ACCESS_SECRET_KEY;
// Git references only its name.
type FlinkConfig struct {
	Checkpoints FlinkCheckpoints `yaml:"checkpoints"`
}

type FlinkCheckpoints struct {
	EndpointURL       string              `yaml:"endpointURL"`
	Bucket            string              `yaml:"bucket"`
	CredentialsSecret string              `yaml:"credentialsSecret"`
	CASecret          *SecretKeyReference `yaml:"caSecret,omitempty"`
}

const FlinkNamespace = "data-flink"

func (c Config) validateFlink() []string {
	settings := c.Spec.Flink
	if settings == nil {
		return nil
	}
	var problems []string
	checkpoints := settings.Checkpoints
	if !validVaultAddress(checkpoints.EndpointURL) {
		problems = append(problems, "spec.flink.checkpoints.endpointURL must be an https S3-compatible origin without credentials, path, query or fragment")
	}
	if !validBucket(checkpoints.Bucket) {
		problems = append(problems, "spec.flink.checkpoints.bucket must be a valid S3 bucket name")
	}
	if !validName(checkpoints.CredentialsSecret) {
		problems = append(problems, "spec.flink.checkpoints.credentialsSecret must name a Secret in "+FlinkNamespace)
	}
	if checkpoints.CASecret != nil && (!validName(checkpoints.CASecret.Name) || !secretKeyPattern.MatchString(checkpoints.CASecret.Key)) {
		problems = append(problems, "spec.flink.checkpoints.caSecret must reference a Secret name and data key")
	}
	return problems
}

func (c Config) RequireFlink() (FlinkConfig, error) {
	if c.Spec.Flink == nil {
		return FlinkConfig{}, fmt.Errorf("flink requires spec.flink with its off-host checkpoint contract")
	}
	if problems := c.validateFlink(); len(problems) > 0 {
		return FlinkConfig{}, &ValidationError{Problems: problems}
	}
	settings := *c.Spec.Flink
	if settings.Checkpoints.CASecret != nil {
		ca := *settings.Checkpoints.CASecret
		settings.Checkpoints.CASecret = &ca
	}
	return settings, nil
}
