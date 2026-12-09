package config

import "fmt"

// ClickHouseConfig declares one Bareplane-owned ClickHouse server on a
// retained claim, with native backups to an off-host S3-compatible bucket.
// AuthSecret holds the key `password`; Backup.CredentialsSecret holds
// ACCESS_KEY_ID and ACCESS_SECRET_KEY. Git references only their names.
type ClickHouseConfig struct {
	StorageGiB int              `yaml:"storageGiB"`
	AuthSecret string           `yaml:"authSecret"`
	Backup     ClickHouseBackup `yaml:"backup"`
}

type ClickHouseBackup struct {
	EndpointURL       string              `yaml:"endpointURL"`
	Bucket            string              `yaml:"bucket"`
	CredentialsSecret string              `yaml:"credentialsSecret"`
	CASecret          *SecretKeyReference `yaml:"caSecret,omitempty"`
}

const (
	ClickHouseNamespace   = "data-clickhouse"
	ClickHouseClientLabel = "bareplane.io/clickhouse-client"
)

func (c Config) validateClickHouse() []string {
	settings := c.Spec.ClickHouse
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Storage == nil || c.Spec.Storage.Strategy != "existing-class" {
		problems = append(problems, "spec.clickhouse requires spec.storage.strategy existing-class: its data needs a dynamically provisioned claim")
	}
	if settings.StorageGiB < 1 || settings.StorageGiB > 4096 {
		problems = append(problems, "spec.clickhouse.storageGiB must be between 1 and 4096")
	}
	if !validName(settings.AuthSecret) {
		problems = append(problems, "spec.clickhouse.authSecret must name a Secret in "+ClickHouseNamespace)
	}
	backup := settings.Backup
	if !validVaultAddress(backup.EndpointURL) {
		problems = append(problems, "spec.clickhouse.backup.endpointURL must be an https S3-compatible origin without credentials, path, query or fragment")
	}
	if !validBucket(backup.Bucket) {
		problems = append(problems, "spec.clickhouse.backup.bucket must be a valid S3 bucket name")
	}
	if !validName(backup.CredentialsSecret) {
		problems = append(problems, "spec.clickhouse.backup.credentialsSecret must name a Secret in "+ClickHouseNamespace)
	}
	if backup.CASecret != nil && (!validName(backup.CASecret.Name) || !secretKeyPattern.MatchString(backup.CASecret.Key)) {
		problems = append(problems, "spec.clickhouse.backup.caSecret must reference a Secret name and data key")
	}
	return problems
}

func (c Config) RequireClickHouse() (ClickHouseConfig, error) {
	if c.Spec.ClickHouse == nil {
		return ClickHouseConfig{}, fmt.Errorf("clickhouse requires spec.clickhouse with its volume size, authentication and off-host backup contract")
	}
	if problems := c.validateClickHouse(); len(problems) > 0 {
		return ClickHouseConfig{}, &ValidationError{Problems: problems}
	}
	settings := *c.Spec.ClickHouse
	if settings.Backup.CASecret != nil {
		ca := *settings.Backup.CASecret
		settings.Backup.CASecret = &ca
	}
	return settings, nil
}
