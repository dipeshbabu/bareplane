package config

import "fmt"

// RedisConfig declares one Bareplane-owned Redis-compatible (Valkey) server
// with append-only persistence on a retained claim. AuthSecret, created out of
// band in RedisNamespace, holds the key auth.conf with a `requirepass` line.
type RedisConfig struct {
	StorageGiB int    `yaml:"storageGiB"`
	AuthSecret string `yaml:"authSecret"`
}

const (
	RedisNamespace   = "data-redis"
	RedisClientLabel = "bareplane.io/redis-client"
)

func (c Config) validateRedis() []string {
	settings := c.Spec.Redis
	if settings == nil {
		return nil
	}
	var problems []string
	if c.Spec.Storage == nil || c.Spec.Storage.Strategy != "existing-class" {
		problems = append(problems, "spec.redis requires spec.storage.strategy existing-class: its append-only file needs a dynamically provisioned claim")
	}
	if settings.StorageGiB < 1 || settings.StorageGiB > 1024 {
		problems = append(problems, "spec.redis.storageGiB must be between 1 and 1024")
	}
	if !validName(settings.AuthSecret) {
		problems = append(problems, "spec.redis.authSecret must name a Secret in "+RedisNamespace)
	}
	return problems
}

func (c Config) RequireRedis() (RedisConfig, error) {
	if c.Spec.Redis == nil {
		return RedisConfig{}, fmt.Errorf("redis requires spec.redis with its volume size and authentication Secret reference")
	}
	if problems := c.validateRedis(); len(problems) > 0 {
		return RedisConfig{}, &ValidationError{Problems: problems}
	}
	return *c.Spec.Redis, nil
}
