package config

import "fmt"

// TrinoConfig declares one Bareplane-owned Trino cluster that queries the
// Bareplane Postgres database. The catalog credential Secret is created out of
// band in TrinoNamespace with the keys username and password.
type TrinoConfig struct {
	Workers                   int    `yaml:"workers"`
	PostgresCredentialsSecret string `yaml:"postgresCredentialsSecret"`
}

const (
	TrinoNamespace = "data-trino"
	// Pods in namespaces carrying this label may reach the Trino coordinator.
	TrinoClientLabel = "bareplane.io/trino-client"
)

func (c Config) validateTrino() []string {
	settings := c.Spec.Trino
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Postgres == nil {
		problems = append(problems, "spec.trino requires spec.postgres: its catalog queries the Bareplane Postgres database")
	}
	if settings.Workers < 0 || settings.Workers > 8 {
		problems = append(problems, "spec.trino.workers must be between 0 and 8")
	}
	if !validName(settings.PostgresCredentialsSecret) {
		problems = append(problems, "spec.trino.postgresCredentialsSecret must name a Secret in "+TrinoNamespace)
	}
	return problems
}

func (c Config) RequireTrino() (TrinoConfig, error) {
	if c.Spec.Trino == nil {
		return TrinoConfig{}, fmt.Errorf("trino requires spec.trino with its worker count and Postgres catalog credential reference")
	}
	if problems := c.validateTrino(); len(problems) > 0 {
		return TrinoConfig{}, &ValidationError{Problems: problems}
	}
	return *c.Spec.Trino, nil
}
