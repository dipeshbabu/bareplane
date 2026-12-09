package config

import "fmt"

// AirflowConfig declares one Bareplane-owned Airflow whose metadata lives in
// the Bareplane Postgres database. RuntimeSecret, created out of band in
// AirflowNamespace, carries every credential the components share.
type AirflowConfig struct {
	RuntimeSecret string `yaml:"runtimeSecret"`
}

const (
	AirflowNamespace   = "data-airflow"
	AirflowClientLabel = "bareplane.io/airflow-client"
)

// AirflowSecretKeys are the keys RuntimeSecret must contain; Git references
// only their names.
var AirflowSecretKeys = []string{"connection", "fernet-key", "jwt-secret", "api-secret-key", "admin-username", "admin-password"}

func (c Config) validateAirflow() []string {
	settings := c.Spec.Airflow
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Postgres == nil {
		problems = append(problems, "spec.airflow requires spec.postgres: its metadata database is the Bareplane Postgres cluster")
	}
	if !validName(settings.RuntimeSecret) {
		problems = append(problems, "spec.airflow.runtimeSecret must name a Secret in "+AirflowNamespace)
	}
	return problems
}

func (c Config) RequireAirflow() (AirflowConfig, error) {
	if c.Spec.Airflow == nil {
		return AirflowConfig{}, fmt.Errorf("airflow requires spec.airflow with its runtime Secret reference")
	}
	if problems := c.validateAirflow(); len(problems) > 0 {
		return AirflowConfig{}, &ValidationError{Problems: problems}
	}
	return *c.Spec.Airflow, nil
}
