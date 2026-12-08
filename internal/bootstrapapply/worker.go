package bootstrapapply

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/dipeshbabu/bareplane/internal/config"
	"github.com/dipeshbabu/bareplane/internal/project"
	"github.com/dipeshbabu/bareplane/internal/sshtrust"
	"github.com/dipeshbabu/bareplane/internal/topology"
)

// WorkerReplacementFilename records a retired worker awaiting reprovisioning.
const WorkerReplacementFilename = "replace-worker.json"

// WorkerReplacement binds a retirement to the exact recorded bootstrap and the
// public SSH trust that existed before the machine was reprovisioned.
type WorkerReplacement struct {
	Version    int    `json:"version"`
	Cluster    string `json:"cluster"`
	Node       string `json:"node"`
	Stage      string `json:"stage"`
	Role       string `json:"role,omitempty"`
	Contract   string `json:"contractSHA256"`
	Trust      string `json:"trustSHA256"`
	KnownHosts string `json:"knownHosts"`
}

func (r WorkerReplacement) validate() error {
	if r.Version != 1 || r.Cluster == "" || r.Node == "" || r.Stage != "retired" || (r.Role != "" && r.Role != "control-plane") || !validDigest(r.Contract) ||
		!validDigest(r.Trust) || len(r.KnownHosts) > sshtrust.MaximumKnownHostsSize {
		return errors.New("worker replacement record is invalid")
	}
	return nil
}

// ReadWorkerReplacement is read-only and refuses redirected or malformed state.
func ReadWorkerReplacement(configPath string) (WorkerReplacement, bool, error) {
	dir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return WorkerReplacement{}, false, err
	}
	path := filepath.Join(dir, WorkerReplacementFilename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return WorkerReplacement{}, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2*sshtrust.MaximumKnownHostsSize {
		return WorkerReplacement{}, false, errors.New("worker replacement record must be a bounded regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return WorkerReplacement{}, false, errors.New("worker replacement record must have owner-only permissions")
	}
	file, err := os.Open(path)
	if err != nil {
		return WorkerReplacement{}, false, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 2*sshtrust.MaximumKnownHostsSize+1))
	if err != nil {
		return WorkerReplacement{}, false, errors.New("worker replacement record is unreadable")
	}
	var record WorkerReplacement
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil || record.validate() != nil {
		return WorkerReplacement{}, false, errors.New("worker replacement record is malformed")
	}
	return record, true, nil
}

func saveWorkerReplacement(configPath string, record WorkerReplacement) error {
	if err := record.validate(); err != nil {
		return err
	}
	dir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	staging, err := os.CreateTemp(dir, ".replace-worker-")
	if err != nil {
		return errors.New("cannot stage the worker replacement record")
	}
	name := staging.Name()
	defer os.Remove(name)
	_, writeErr := staging.Write(append(data, '\n'))
	syncErr := staging.Sync()
	closeErr := staging.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return errors.New("cannot write the worker replacement record")
	}
	return os.Rename(name, filepath.Join(dir, WorkerReplacementFilename))
}

func removeWorkerReplacement(configPath string) error {
	dir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, WorkerReplacementFilename)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// replacementHostName returns the known_hosts name of a replaceable machine.
// Control planes must not be the primary, which holds the initialization and
// CA ownership records, and need at least three members so one can leave.
func replacementHostName(cfg config.Config, node string, controlPlane bool) (string, error) {
	topo, err := topology.Build(cfg)
	if err != nil {
		return "", err
	}
	want := "worker"
	if controlPlane {
		want = "control-plane"
		controls := 0
		for _, machine := range topo.Machines {
			if machine.Role == "control-plane" {
				controls++
			}
		}
		if node == primaryControlPlane(cfg) {
			return "", fmt.Errorf("%s is the primary control plane; it holds the cluster initialization records and cannot be replaced with this workflow", node)
		}
		if controls < 3 {
			return "", errors.New("control-plane replacement needs at least three control planes so etcd keeps quorum")
		}
	}
	for _, machine := range topo.Machines {
		if machine.Name == node {
			if machine.Role != want {
				return "", fmt.Errorf("%s is a %s; use the %s replacement workflow", node, machine.Role, machine.Role)
			}
			address := cfg.Spec.Bootstrap.SSH.Hosts[node]
			if address == "" {
				return "", fmt.Errorf("%s has no configured SSH address", node)
			}
			return sshtrust.KnownHostsName(address, cfg.Spec.Bootstrap.SSH.EffectivePort()), nil
		}
	}
	return "", fmt.Errorf("%s is not a configured machine", node)
}

func knownHostsEntries(data []byte) map[string]bool {
	entries := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			entries[line] = true
		}
	}
	return entries
}

// trustChangedOnlyFor reports whether every added or removed known_hosts
// entry belongs to host, so a trust rotation cannot hide other identity
// changes inside a worker replacement.
func trustChangedOnlyFor(previous, current []byte, host string) bool {
	before, after := knownHostsEntries(previous), knownHostsEntries(current)
	hostEntries := 0
	for entry := range after {
		if strings.HasPrefix(entry, host+" ") {
			hostEntries++
		}
		if !before[entry] && !strings.HasPrefix(entry, host+" ") {
			return false
		}
	}
	for entry := range before {
		if !after[entry] && !strings.HasPrefix(entry, host+" ") {
			return false
		}
	}
	return hostEntries > 0
}

// retireKubeletTLSReceipts moves the controller's serving-TLS receipts for a
// retired node into a recovery archive so the replacement can be enrolled.
func retireKubeletTLSReceipts(stateDir, node string) error {
	candidates, err := filepath.Glob(filepath.Join(stateDir, "kubelet-tls-"+node+"-*.json"))
	if err != nil {
		return err
	}
	var matches []string
	for _, candidate := range candidates {
		digest := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(candidate), "kubelet-tls-"+node+"-"), ".json")
		if validDigest(digest) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return nil
	}
	archive := filepath.Join(stateDir, "recovery", "replace-worker-"+node)
	if err := os.MkdirAll(archive, 0o700); err != nil {
		return errors.New("cannot create the private replacement archive")
	}
	for _, match := range matches {
		if err := os.Rename(match, filepath.Join(archive, filepath.Base(match))); err != nil {
			return fmt.Errorf("archive retired serving-TLS receipt: %w", err)
		}
	}
	return nil
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("trusted SSH host state is unavailable or unsafe")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("trusted SSH host state is unavailable")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("trusted SSH host state could not be read safely")
	}
	return data, nil
}

// primaryControlPlane matches the inventory's control_plane[0]: machines are
// rendered in name order.
func primaryControlPlane(cfg config.Config) string {
	topo, err := topology.Build(cfg)
	if err != nil {
		return ""
	}
	primary := ""
	for _, machine := range topo.Machines {
		if machine.Role == "control-plane" && (primary == "" || machine.Name < primary) {
			primary = machine.Name
		}
	}
	return primary
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validLimit accepts only the replaced worker, optionally preceded by the
// primary control plane for the join play.
func validLimit(limit, worker string) bool {
	parts := strings.Split(limit, ",")
	if len(parts) == 0 || len(parts) > 2 || parts[len(parts)-1] != worker {
		return false
	}
	for _, part := range parts {
		if !hostLabel.MatchString(part) {
			return false
		}
	}
	return len(parts) == 1 || parts[0] != worker
}

// requireRecentSnapshot demands a verified etcd snapshot taken within the
// last day before an etcd member is removed.
func requireRecentSnapshot(configPath, cluster string, now time.Time) error {
	stateDir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, SnapshotDirectory))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		id := entry.Name()
		if !entry.IsDir() || !ValidSnapshotID(id) {
			continue
		}
		taken, err := time.Parse("20060102T150405Z", id[:16])
		if err != nil || now.Sub(taken) > 24*time.Hour || taken.Sub(now) > 5*time.Minute {
			continue
		}
		if _, err := VerifySnapshot(configPath, cluster, id); err == nil {
			return nil
		}
	}
	return errors.New("removing an etcd member requires a verified etcd snapshot from the last 24 hours; run bareplane bootstrap etcd-snapshot first")
}
