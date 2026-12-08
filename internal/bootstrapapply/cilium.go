package bootstrapapply

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
)

func reviewedCilium(version string) bool {
	for _, reviewed := range config.ReviewedCiliumVersions() {
		if version == reviewed {
			return true
		}
	}
	return false
}

// previousCiliumVersion proves which reviewed Cilium version the recorded
// bootstrap used: the configuration with only spec.kubernetes.ciliumVersion
// replaced must reproduce the recorded contract exactly. Any other change is
// refused, so an upgrade can never adopt unrelated drift.
func previousCiliumVersion(cfg config.Config, recorded string) (string, error) {
	if cfg.Spec.Kubernetes == nil {
		return "", errors.New("spec.kubernetes is required for a Cilium upgrade")
	}
	target := cfg.Spec.Kubernetes.CiliumVersion
	if !reviewedCilium(target) {
		return "", fmt.Errorf("Cilium %s has no reviewed chart and image pins", target)
	}
	previous := ""
	for _, candidate := range config.ReviewedCiliumVersions() {
		if candidate == target {
			continue
		}
		settings := *cfg.Spec.Kubernetes
		settings.CiliumVersion = candidate
		variant := cfg
		variant.Spec.Kubernetes = &settings
		contract, err := contractFor(variant)
		if err != nil {
			return "", err
		}
		if contract == recorded {
			previous = candidate
			break
		}
	}
	if previous == "" {
		return "", errors.New("bootstrap progress differs from the configuration by more than spec.kubernetes.ciliumVersion; a Cilium upgrade cannot adopt other changes")
	}
	from, to := ciliumParts(previous), ciliumParts(target)
	switch {
	case from[0] != to[0] || to[1] < from[1] || (to[1] == from[1] && to[2] < from[2]):
		return "", fmt.Errorf("Cilium %s to %s is a downgrade or major change; it is not supported", previous, target)
	case to[1] > from[1]+1:
		return "", fmt.Errorf("Cilium upgrades one minor version at a time; %s to %s skips a minor", previous, target)
	}
	return previous, nil
}

func ciliumParts(version string) [3]int {
	var parts [3]int
	for i, field := range strings.SplitN(version, ".", 3) {
		parts[i], _ = strconv.Atoi(field)
	}
	return parts
}
