package config

import (
	"fmt"
	"regexp"
	"strings"
)

// PostgresConfig declares one Bareplane-owned CloudNativePG cluster and its
// off-host Barman Cloud object store. Credential values never appear here: the
// Secret is created out of band (or by the secrets layer) in PostgresNamespace.
type PostgresConfig struct {
	Instances  int            `yaml:"instances"`
	StorageGiB int            `yaml:"storageGiB"`
	Backup     PostgresBackup `yaml:"backup"`
}

type PostgresBackup struct {
	EndpointURL       string              `yaml:"endpointURL"`
	Bucket            string              `yaml:"bucket"`
	CredentialsSecret string              `yaml:"credentialsSecret"`
	CASecret          *SecretKeyReference `yaml:"caSecret,omitempty"`
	RetentionDays     int                 `yaml:"retentionDays"`
}

type SecretKeyReference struct {
	Name string `yaml:"name"`
	Key  string `yaml:"key"`
}

const (
	PostgresNamespace   = "data-postgres"
	PostgresClusterName = "bareplane-postgres"
	// The credential Secret must carry exactly these keys; they are references,
	// never values, in the rendered ObjectStore.
	PostgresAccessKeyIDKey     = "ACCESS_KEY_ID"
	PostgresSecretAccessKeyKey = "ACCESS_SECRET_KEY"
)

var (
	bucketPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	secretKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,253}$`)
	ipLikeBucket     = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)
)

func validBucket(value string) bool {
	return bucketPattern.MatchString(value) && !strings.Contains(value, "..") && !strings.Contains(value, ".-") &&
		!strings.Contains(value, "-.") && !ipLikeBucket.MatchString(value)
}

func (c Config) validatePostgres() []string {
	settings := c.Spec.Postgres
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Storage == nil || c.Spec.Storage.Strategy != "existing-class" {
		problems = append(problems, "spec.postgres requires spec.storage.strategy existing-class: each instance, replica and restore needs a dynamically provisioned claim")
	}
	if settings.Instances < 1 || settings.Instances > 3 {
		problems = append(problems, "spec.postgres.instances must be between 1 and 3")
	}
	if settings.StorageGiB < 1 || settings.StorageGiB > 1024 {
		problems = append(problems, "spec.postgres.storageGiB must be between 1 and 1024")
	}
	backup := settings.Backup
	if !validVaultAddress(backup.EndpointURL) {
		problems = append(problems, "spec.postgres.backup.endpointURL must be an https S3-compatible origin without credentials, path, query or fragment")
	}
	if !validBucket(backup.Bucket) {
		problems = append(problems, "spec.postgres.backup.bucket must be a valid S3 bucket name")
	}
	if !validName(backup.CredentialsSecret) {
		problems = append(problems, "spec.postgres.backup.credentialsSecret must name a Secret in "+PostgresNamespace)
	}
	if backup.CASecret != nil && (!validName(backup.CASecret.Name) || !secretKeyPattern.MatchString(backup.CASecret.Key)) {
		problems = append(problems, "spec.postgres.backup.caSecret must reference a Secret name and data key")
	}
	if backup.RetentionDays < 1 || backup.RetentionDays > 3650 {
		problems = append(problems, "spec.postgres.backup.retentionDays must be between 1 and 3650")
	}
	return problems
}

func (c Config) RequirePostgres() (PostgresConfig, error) {
	if c.Spec.Postgres == nil {
		return PostgresConfig{}, fmt.Errorf("postgres requires spec.postgres with its instance, volume and off-host backup contract")
	}
	if problems := c.validatePostgres(); len(problems) > 0 {
		return PostgresConfig{}, &ValidationError{Problems: problems}
	}
	settings := *c.Spec.Postgres
	if settings.Backup.CASecret != nil {
		ca := *settings.Backup.CASecret
		settings.Backup.CASecret = &ca
	}
	return settings, nil
}
