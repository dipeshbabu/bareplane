// Package upgradeplan decides, without changing anything, whether a recorded
// Bareplane cluster can move to the configured Kubernetes version and in which
// order. Upgrades are never treated as a blind bootstrap rerun.
package upgradeplan

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Kind classifies the requested Kubernetes version change.
type Kind string

const (
	KindNone  Kind = "none"
	KindPatch Kind = "patch"
	KindMinor Kind = "minor"
)

// Node is the read-only view of one observed Kubernetes node.
type Node struct {
	Name         string
	ControlPlane bool
	Ready        bool
	Kubelet      string
}

// Observed is the read-only live cluster view used for planning.
type Observed struct {
	Server string
	Client string
	Nodes  []Node
}

// Desired is the configured target and topology.
type Desired struct {
	Version       string
	ControlPlanes int
	Workers       int
	// SupportedMinimum is inclusive and SupportedMaximum exclusive.
	SupportedMinimum string
	SupportedMaximum string
}

// Plan is a supported upgrade decision. Refusals are returned as *Refusal.
type Plan struct {
	Kind    Kind
	Current string
	Target  string
	Steps   []string
}

// Refusal lists every reason a plan cannot be produced.
type Refusal struct {
	Reasons []string
}

func (r *Refusal) Error() string {
	return "upgrade plan refused: " + strings.Join(r.Reasons, "; ")
}

type version struct{ major, minor, patch int }

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch) }

func (v version) less(other version) bool {
	if v.major != other.major {
		return v.major < other.major
	}
	if v.minor != other.minor {
		return v.minor < other.minor
	}
	return v.patch < other.patch
}

// parseVersion accepts exactly MAJOR.MINOR.PATCH with an optional leading "v".
// Pre-release, build metadata and distribution suffixes are ambiguous for
// kubeadm skew decisions and are rejected.
func parseVersion(value string) (version, bool) {
	trimmed := strings.TrimPrefix(value, "v")
	parts := strings.Split(trimmed, ".")
	if len(parts) != 3 {
		return version{}, false
	}
	var numbers [3]int
	for i, part := range parts {
		if part == "" || len(part) > 6 || (len(part) > 1 && part[0] == '0') {
			return version{}, false
		}
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 {
			return version{}, false
		}
		numbers[i] = number
	}
	return version{numbers[0], numbers[1], numbers[2]}, true
}

// Decide applies the Kubernetes/kubeadm version-skew policy to an observed
// cluster. It is pure: it performs no I/O.
func Decide(observed Observed, desired Desired) (Plan, error) {
	var reasons []string
	refuse := func(format string, args ...any) { reasons = append(reasons, fmt.Sprintf(format, args...)) }

	target, targetOK := parseVersion(desired.Version)
	minimum, minimumOK := parseVersion(desired.SupportedMinimum)
	maximum, maximumOK := parseVersion(desired.SupportedMaximum)
	if !targetOK || !minimumOK || !maximumOK {
		return Plan{}, &Refusal{Reasons: []string{"configured or supported Kubernetes versions are not exact MAJOR.MINOR.PATCH versions"}}
	}
	current, currentOK := parseVersion(observed.Server)
	if !currentOK {
		return Plan{}, &Refusal{Reasons: []string{"the API server reported an ambiguous or non-release Kubernetes version"}}
	}

	inRange := func(v version) bool { return !v.less(minimum) && v.less(maximum) }
	if !inRange(current) {
		refuse("observed API server version %s is outside Bareplane's supported range >= %s and < %s", current, minimum, maximum)
	}
	if !inRange(target) {
		refuse("configured version %s is outside Bareplane's supported range >= %s and < %s", target, minimum, maximum)
	}

	if client, ok := parseVersion(observed.Client); !ok {
		refuse("controller kubectl reported an ambiguous version")
	} else if client.major != current.major || abs(client.minor-current.minor) > 1 {
		refuse("controller kubectl %s is outside the supported skew of one minor version from the API server %s", client, current)
	}

	controlPlanes, workers := 0, 0
	names := map[string]bool{}
	for _, node := range observed.Nodes {
		if node.Name == "" || names[node.Name] {
			refuse("the API returned a missing or duplicate node name")
			continue
		}
		names[node.Name] = true
		if node.ControlPlane {
			controlPlanes++
		} else {
			workers++
		}
		if !node.Ready {
			refuse("node %s is not Ready; restore health before planning an upgrade", node.Name)
		}
		kubelet, ok := parseVersion(node.Kubelet)
		switch {
		case !ok:
			refuse("node %s reported an ambiguous kubelet version", node.Name)
		case kubelet != current:
			refuse("node %s runs kubelet %s but the API server is %s; the cluster is skewed or mid-upgrade and needs explicit recovery", node.Name, kubelet, current)
		}
	}
	if controlPlanes == 0 {
		refuse("no control-plane nodes were observed")
	}
	if controlPlanes != desired.ControlPlanes || workers != desired.Workers {
		refuse("observed %d control-plane and %d worker nodes, but configuration desires %d and %d; reconcile topology before upgrading", controlPlanes, workers, desired.ControlPlanes, desired.Workers)
	}

	kind := KindNone
	switch {
	case target == current:
	case target.less(current):
		refuse("configured version %s is older than the running %s; Kubernetes downgrades are not supported", target, current)
	case target.major != current.major:
		refuse("major Kubernetes version changes are not supported")
	case target.minor == current.minor:
		kind = KindPatch
	case target.minor == current.minor+1:
		kind = KindMinor
	default:
		var intermediate []string
		for minor := current.minor + 1; minor < target.minor; minor++ {
			intermediate = append(intermediate, fmt.Sprintf("%d.%d.x", current.major, minor))
		}
		refuse("kubeadm upgrades one minor version at a time; upgrade through %s before %s", strings.Join(intermediate, ", "), target)
	}

	if len(reasons) > 0 {
		sort.Strings(reasons)
		return Plan{}, &Refusal{Reasons: reasons}
	}
	plan := Plan{Kind: kind, Current: current.String(), Target: target.String()}
	if kind != KindNone {
		plan.Steps = steps(observed.Nodes, target)
	}
	return plan, nil
}

func steps(nodes []Node, target version) []string {
	var controlPlanes, workers []string
	for _, node := range nodes {
		if node.ControlPlane {
			controlPlanes = append(controlPlanes, node.Name)
		} else {
			workers = append(workers, node.Name)
		}
	}
	sort.Strings(controlPlanes)
	sort.Strings(workers)
	v := "v" + target.String()
	result := []string{
		"take and verify an etcd snapshot, and confirm a maintenance window",
		fmt.Sprintf("install kubectl %s on the controller and review Cilium/kube-vip compatibility for %s", v, v),
		fmt.Sprintf("%s: upgrade kubeadm to %s, run 'kubeadm upgrade plan', then 'kubeadm upgrade apply %s'", controlPlanes[0], v, v),
		fmt.Sprintf("%s: drain, upgrade kubelet and kubectl to %s, restart kubelet, uncordon", controlPlanes[0], v),
	}
	for _, name := range controlPlanes[1:] {
		result = append(result, fmt.Sprintf("%s: upgrade kubeadm to %s, run 'kubeadm upgrade node', drain, upgrade kubelet and kubectl, restart kubelet, uncordon", name, v))
	}
	for _, name := range workers {
		result = append(result, fmt.Sprintf("%s: drain, upgrade kubeadm to %s, run 'kubeadm upgrade node', upgrade kubelet and kubectl, restart kubelet, uncordon", name, v))
	}
	return append(result, "verify every node at "+v+" and run the full bootstrap health gate")
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
