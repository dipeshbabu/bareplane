package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	FlinkOperatorVersion = "1.16.1"
	FlinkVersion         = "2.2.1"
	FlinkImage           = "flink:2.2.1-java21@sha256:82ca091daa29a61c790a5eeb657c10fc8cc068952b714909dd19e79a4e809584"
)

// FlinkStateDirectory is where every job in the Flink namespace keeps its
// checkpoints and savepoints, one prefix per Bareplane cluster.
func FlinkStateDirectory(cfg config.Config, settings config.FlinkConfig) string {
	return "s3://" + settings.Checkpoints.Bucket + "/" + cfg.Metadata.Name + "/flink"
}

// renderFlinkDefaults appends cluster defaults to the operator configuration;
// the operator merges these Flink options into every FlinkDeployment it runs.
func renderFlinkDefaults(cfg config.Config, files map[string][]byte) error {
	settings, err := cfg.RequireFlink()
	if err != nil {
		return err
	}
	name := "components/flink/operator.yaml"
	payload, present := files[name]
	if !present {
		return errors.New("the Flink operator's reviewed payload is missing")
	}
	state := FlinkStateDirectory(cfg, settings)
	defaults := strings.Join([]string{
		"# Bareplane: every job checkpoints to the off-host bucket and keeps savepoints beside them.",
		"state.checkpoints.dir: " + state + "/checkpoints",
		"state.savepoints.dir: " + state + "/savepoints",
		"execution.checkpointing.externalized-checkpoint-retention: RETAIN_ON_CANCELLATION",
		"s3.endpoint: " + strings.TrimSuffix(settings.Checkpoints.EndpointURL, "/"),
		"fs.s3a.endpoint.region: us-east-1",
		"s3.path.style.access: true",
		"kubernetes.operator.savepoint.history.max.count: 5",
		// Native savepoints work with every state backend and API, including
		// Flink 2 state that cannot yet be written in the canonical format.
		"kubernetes.operator.savepoint.format.type: NATIVE",
	}, "\n") + "\n"
	documents := strings.Split(string(payload), "\n---\n")
	found := 0
	for index, document := range documents {
		if !strings.Contains(document, "kind: ConfigMap") || !strings.Contains(document, "name: flink-operator-config") {
			continue
		}
		var configMap map[string]any
		if err := yaml.Unmarshal([]byte(document), &configMap); err != nil {
			return fmt.Errorf("decode the Flink operator configuration: %w", err)
		}
		data, _ := configMap["data"].(map[string]any)
		existing, _ := data["config.yaml"].(string)
		if existing == "" {
			return errors.New("the Flink operator configuration has no config.yaml")
		}
		data["config.yaml"] = strings.TrimRight(existing, "\n") + "\n" + defaults
		var output bytes.Buffer
		encoder := yaml.NewEncoder(&output)
		encoder.SetIndent(2)
		if err := encoder.Encode(configMap); err != nil {
			return err
		}
		if err := encoder.Close(); err != nil {
			return err
		}
		documents[index] = strings.TrimRight(output.String(), "\n")
		found++
	}
	if found != 1 {
		return errors.New("the Flink operator payload must contain exactly one operator configuration")
	}
	files[name] = []byte(strings.Join(documents, "\n---\n"))
	namespace := map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{
		"name": config.FlinkNamespace, "labels": map[string]string{"pod-security.kubernetes.io/enforce": "restricted"},
		"annotations": map[string]string{"bareplane.io/cluster": cfg.Metadata.Name, "bareplane.io/component": "flink", "argocd.argoproj.io/sync-wave": "-30"},
	}}
	data, err := yaml.Marshal(namespace)
	if err != nil {
		return err
	}
	files["components/flink/namespace.yaml"] = data
	return nil
}
