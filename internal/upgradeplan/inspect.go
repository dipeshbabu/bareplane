package upgradeplan

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/dipeshbabu/bareplane/internal/bootstrapapply"
	"github.com/dipeshbabu/bareplane/internal/config"
	"github.com/dipeshbabu/bareplane/internal/project"
)

// Inspect checks local ownership state, reads the live cluster and decides a
// plan. It never acquires locks, writes state, or changes the cluster.
func Inspect(ctx context.Context, configPath string, reader Reader) (Plan, error) {
	file, err := os.Open(configPath)
	if err != nil {
		return Plan{}, fmt.Errorf("open configuration: %w", err)
	}
	cfg, loadErr := config.Load(file)
	closeErr := file.Close()
	if loadErr != nil {
		return Plan{}, fmt.Errorf("load configuration: %w", loadErr)
	}
	if closeErr != nil {
		return Plan{}, fmt.Errorf("close configuration: %w", closeErr)
	}
	if err := cfg.ValidateKubernetesBootstrap(); err != nil {
		return Plan{}, err
	}

	progress, exists, err := bootstrapapply.ReadProgress(configPath)
	switch {
	case err != nil:
		return Plan{}, errors.New("bootstrap progress is unavailable or invalid; run 'bareplane bootstrap diagnose'")
	case !exists:
		return Plan{}, errors.New("no recorded Bareplane bootstrap; an untracked cluster is never adopted for upgrade")
	case progress.Cluster != cfg.Metadata.Name:
		return Plan{}, errors.New("recorded bootstrap progress belongs to a different cluster name")
	case !progress.Complete():
		return Plan{}, errors.New("bootstrap is incomplete or interrupted; finish or recover it before planning an upgrade")
	}
	if _, pending, err := bootstrapapply.ReadReset(configPath); err != nil || pending {
		return Plan{}, errors.New("a bootstrap reset is pending or unreadable; finish the approved reset first")
	}
	lock, err := project.InspectBootstrapOperation(configPath)
	if err != nil {
		return Plan{}, errors.New("the bootstrap operation lock is unreadable; inspect it on the original controller")
	}
	if lock.Present {
		return Plan{}, fmt.Errorf("bootstrap operation %q (pid %d) is active; wait for it before planning", lock.Operation, lock.PID)
	}
	stateDir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return Plan{}, err
	}
	kubeconfig, err := CheckKubeconfig(stateDir)
	if err != nil {
		return Plan{}, err
	}

	observed, err := reader.Read(ctx, kubeconfig)
	if err != nil {
		return Plan{}, err
	}
	desired := Desired{Version: cfg.Spec.Kubernetes.Version}
	desired.SupportedMinimum, desired.SupportedMaximum = config.SupportedKubernetesRange()
	for _, group := range cfg.Spec.Nodes {
		if group.Role == "control-plane" {
			desired.ControlPlanes += group.Count
		} else {
			desired.Workers += group.Count
		}
	}
	return Decide(observed, desired)
}
