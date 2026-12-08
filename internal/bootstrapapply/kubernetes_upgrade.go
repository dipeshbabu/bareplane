package bootstrapapply

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"github.com/dipeshbabu/bareplane/internal/project"
)

// KubernetesUpgradeFilename records an in-progress rolling upgrade so an
// interrupted, partially upgraded cluster can resume from the same version.
const KubernetesUpgradeFilename = "kubernetes-upgrade.json"

var upgradeVersion = regexp.MustCompile(`^1\.(35|36)\.(0|[1-9][0-9]*)$`)

// KubernetesUpgrade is the private in-progress upgrade record.
type KubernetesUpgrade struct {
	Version  int    `json:"version"`
	Cluster  string `json:"cluster"`
	From     string `json:"from"`
	To       string `json:"to"`
	Contract string `json:"contractSHA256"`
}

// ReadKubernetesUpgrade returns a pending upgrade record, if any.
func ReadKubernetesUpgrade(configPath string) (KubernetesUpgrade, bool, error) {
	dir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return KubernetesUpgrade{}, false, err
	}
	data, err := readBoundedFile(filepath.Join(dir, KubernetesUpgradeFilename), 4096)
	if err != nil {
		if _, statErr := os.Lstat(filepath.Join(dir, KubernetesUpgradeFilename)); errors.Is(statErr, os.ErrNotExist) {
			return KubernetesUpgrade{}, false, nil
		}
		return KubernetesUpgrade{}, false, errors.New("the Kubernetes upgrade record is unreadable")
	}
	var record KubernetesUpgrade
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil || record.Version != 1 || !upgradeVersion.MatchString(record.From) ||
		!upgradeVersion.MatchString(record.To) || !validDigest(record.Contract) {
		return KubernetesUpgrade{}, false, errors.New("the Kubernetes upgrade record is malformed")
	}
	return record, true, nil
}

func writeKubernetesUpgrade(stateDir string, record KubernetesUpgrade) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	staging, err := os.CreateTemp(stateDir, ".kubernetes-upgrade-")
	if err != nil {
		return errors.New("cannot stage the Kubernetes upgrade record")
	}
	name := staging.Name()
	defer os.Remove(name)
	_, writeErr := staging.Write(append(data, '\n'))
	closeErr := staging.Close()
	if writeErr != nil || closeErr != nil {
		return errors.New("cannot write the Kubernetes upgrade record")
	}
	return os.Rename(name, filepath.Join(stateDir, KubernetesUpgradeFilename))
}

func versionParts(value string) [3]int {
	var parts [3]int
	for i, field := range strings.SplitN(value, ".", 3) {
		parts[i], _ = strconv.Atoi(field)
	}
	return parts
}

// proveKubernetesUpgrade checks the version step and that the configuration
// with only spec.kubernetes.version set to from reproduces recorded progress.
func proveKubernetesUpgrade(cfg config.Config, from, recorded string) error {
	target := cfg.Spec.Kubernetes.Version
	if !upgradeVersion.MatchString(from) || !upgradeVersion.MatchString(target) {
		return errors.New("Kubernetes upgrades are supported only between reviewed 1.35 and 1.36 releases")
	}
	a, b := versionParts(from), versionParts(target)
	switch {
	case a == b:
		return errors.New("the cluster already runs the configured Kubernetes version")
	case b[0] != a[0] || b[1] < a[1] || (b[1] == a[1] && b[2] < a[2]):
		return fmt.Errorf("Kubernetes %s to %s is a downgrade; it is not supported", from, target)
	case b[1] > a[1]+1:
		return fmt.Errorf("kubeadm upgrades one minor version at a time; %s to %s skips a minor", from, target)
	}
	settings := *cfg.Spec.Kubernetes
	settings.Version = from
	variant := cfg
	variant.Spec.Kubernetes = &settings
	contract, err := contractFor(variant)
	if err != nil {
		return err
	}
	if contract != recorded {
		return errors.New("bootstrap progress differs from the configuration by more than spec.kubernetes.version; an upgrade cannot adopt other changes")
	}
	return nil
}

// refuseServingTLSReceipts blocks upgrades on clusters with kubelet serving
// TLS receipts, which bind the Kubernetes version into node identity and do
// not yet have a reviewed upgrade transition.
func refuseServingTLSReceipts(stateDir string) error {
	matches, err := filepath.Glob(filepath.Join(stateDir, "kubelet-tls-*.json"))
	if err != nil {
		return err
	}
	if len(matches) > 0 {
		return errors.New("kubelet serving TLS receipts bind the current Kubernetes version; upgrading clusters with bootstrap kubelet-tls is not supported yet")
	}
	return nil
}
