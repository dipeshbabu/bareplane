package config

import (
	"fmt"
	"regexp"
)

// SupersetConfig declares one Bareplane-owned Superset whose metadata lives in
// the Bareplane Postgres and which queries data through Trino. Image must be a
// digest-pinned build of images/superset (the official image has no Postgres
// or Trino driver). RuntimeSecret holds secret-key, database-uri,
// admin-username and admin-password; Git references only its name.
type SupersetConfig struct {
	Image         string `yaml:"image"`
	RuntimeSecret string `yaml:"runtimeSecret"`
}

const (
	SupersetNamespace   = "data-superset"
	SupersetClientLabel = "bareplane.io/superset-client"
)

var digestPinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]{0,254}@sha256:[a-f0-9]{64}$`)

func (c Config) validateSuperset() []string {
	settings := c.Spec.Superset
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Postgres == nil || c.Spec.Trino == nil {
		problems = append(problems, "spec.superset requires spec.postgres for its metadata and spec.trino for its queries")
	}
	if !digestPinnedImage.MatchString(settings.Image) {
		problems = append(problems, "spec.superset.image must be a digest-pinned build of images/superset (name@sha256:<digest>)")
	}
	if !validName(settings.RuntimeSecret) {
		problems = append(problems, "spec.superset.runtimeSecret must name a Secret in "+SupersetNamespace)
	}
	return problems
}

func (c Config) RequireSuperset() (SupersetConfig, error) {
	if c.Spec.Superset == nil {
		return SupersetConfig{}, fmt.Errorf("superset requires spec.superset with its digest-pinned image and runtime Secret reference")
	}
	if problems := c.validateSuperset(); len(problems) > 0 {
		return SupersetConfig{}, &ValidationError{Problems: problems}
	}
	return *c.Spec.Superset, nil
}
