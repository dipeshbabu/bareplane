package bootstrapapply

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/dipeshbabu/bareplane/internal/bootstrapdoctor"
	"github.com/dipeshbabu/bareplane/internal/bootstrappreflight"
	"github.com/dipeshbabu/bareplane/internal/doctor"
	"github.com/dipeshbabu/bareplane/internal/project"
	"github.com/dipeshbabu/bareplane/internal/sshtrust"
)

const PhaseTimeout = 45 * time.Minute

var (
	ErrApprovalRequired = errors.New("bootstrap approval must exactly match the configured cluster name")
	ErrCheckUnsupported = errors.New("bootstrap apply cannot safely model kubeadm or health workloads in check mode; use bootstrap doctor, bootstrap preflight, and validate.yaml")
	phases              = [...]string{"host_prepare", "kubernetes_install", "api_vip", "control_plane_init", "cilium", "join", "kubeconfig", "health"}
)

func Phases() []string { return append([]string(nil), phases[:]...) }

type Request struct {
	Phase                 string
	BundleDir             string
	StateDir              string
	PrivateKeyFile        string
	KnownHostsFile        string
	Log                   io.Writer
	RecoveryID            string
	AllowUnavailableAPI   bool
	Argo                  *ArgoRequest
	KubeletServingTLS     bool
	EtcdSnapshotID        string
	CiliumUpgradeFrom     string
	ReplaceWorker         string
	ReplaceStage          string
	ReplaceControlPlane   bool
	KubernetesUpgradeFrom string
	Limit                 string
}

type Runner func(context.Context, Request) error
type Preflight func(context.Context, bootstrappreflight.Options) doctor.Report
type Event struct{ Phase, Status, Message string }

type Options struct {
	ConfigPath         string
	Approval           string
	Check              bool
	RecoverCredentials bool
	KubeletServingTLS  bool
	EtcdSnapshotID     string
	CiliumUpgrade      bool
	ReplaceWorker      string
	// ReplaceControlPlane selects the control-plane workflow for ReplaceWorker.
	ReplaceControlPlane bool
	// KubernetesUpgradeFrom is the observed running version for a rolling upgrade.
	KubernetesUpgradeFrom string
	Runner                Runner
	Doctor                func(bootstrapdoctor.Options) doctor.Report
	Preflight             Preflight
	ResolveTrust          func(string) (string, error)
	LookPath              bootstrapdoctor.LookPathFunc
	HomeDir               bootstrappreflight.UserHomeDirFunc
	Event                 func(Event)
}

type PhaseError struct{ Phase, LogPath, Reason string }

func (e *PhaseError) Error() string {
	message := fmt.Sprintf("bootstrap phase %s failed or was interrupted; inspect %s privately; incomplete kubeadm state requires explicit recovery before retry", e.Phase, e.LogPath)
	if e.Reason != "" {
		message += "; " + e.Reason
	}
	return message
}

func Apply(ctx context.Context, options Options) (returnErr error) {
	if ctx == nil {
		return errors.New("bootstrap context is nil")
	}
	if options.Check {
		return ErrCheckUnsupported
	}
	if options.KubeletServingTLS && options.RecoverCredentials {
		return errors.New("serving TLS transition cannot be combined with credential recovery")
	}
	if options.KubernetesUpgradeFrom != "" && (options.KubeletServingTLS || options.RecoverCredentials || options.EtcdSnapshotID != "" || options.CiliumUpgrade || options.ReplaceWorker != "") {
		return errors.New("a Kubernetes upgrade cannot be combined with other maintenance")
	}
	if options.ReplaceWorker != "" && (options.KubeletServingTLS || options.RecoverCredentials || options.EtcdSnapshotID != "" || options.CiliumUpgrade) {
		return errors.New("a worker replacement cannot be combined with other maintenance")
	}
	if options.CiliumUpgrade && (options.KubeletServingTLS || options.RecoverCredentials || options.EtcdSnapshotID != "") {
		return errors.New("a Cilium upgrade cannot be combined with other maintenance")
	}
	if options.EtcdSnapshotID != "" && (options.KubeletServingTLS || options.RecoverCredentials || !ValidSnapshotID(options.EtcdSnapshotID)) {
		return errors.New("an etcd snapshot needs a valid identifier and cannot be combined with other maintenance")
	}
	if options.ConfigPath == "" {
		options.ConfigPath = "bareplane.yaml"
	}
	path, err := filepath.Abs(options.ConfigPath)
	if err != nil || !safeControllerPath(path) {
		return errors.New("invalid bootstrap configuration path")
	}
	options.ConfigPath = path
	cfg, err := loadConfiguration(path)
	if err != nil {
		return err
	}
	if options.Approval != cfg.Metadata.Name {
		return ErrApprovalRequired
	}
	if options.Runner == nil && runtime.GOOS != "linux" {
		return errors.New("bootstrap apply must run on a Linux or WSL controller")
	}
	if options.LookPath == nil {
		options.LookPath = exec.LookPath
	}
	if options.HomeDir == nil {
		options.HomeDir = os.UserHomeDir
	}
	if options.Doctor == nil {
		options.Doctor = bootstrapdoctor.Inspect
	}
	if options.Preflight == nil {
		options.Preflight = bootstrappreflight.Inspect
	}
	if options.ResolveTrust == nil {
		options.ResolveTrust = sshtrust.RequireKnownHosts
	}
	if options.Event == nil {
		options.Event = func(Event) {}
	}
	realRunner := options.Runner == nil
	if options.Runner == nil {
		binary, err := options.LookPath("ansible-playbook")
		if err != nil {
			return errors.New("ansible-playbook is required")
		}
		options.Runner = commandRunner(binary)
	}
	bundle, contract, err := verifyBundle(path, cfg)
	if err != nil {
		return err
	}
	knownHosts, err := options.ResolveTrust(path)
	if err != nil {
		return err
	}
	expectedTrust, err := sshtrust.KnownHostsPathFor(path)
	if err != nil || filepath.Clean(knownHosts) != expectedTrust {
		return errors.New("bootstrap requires the project-scoped SSH trust file")
	}
	trust, err := fileFingerprint(knownHosts, sshtrust.MaximumKnownHostsSize)
	if err != nil {
		return err
	}
	lock, err := project.AcquireBootstrapOperation(path, "apply")
	if err != nil {
		return err
	}
	defer func() {
		if err := lock.Release(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	state, exists, err := ReadProgress(path)
	if err != nil {
		return err
	}
	if _, pending, err := ReadReset(path); err != nil {
		return err
	} else if pending {
		return errors.New("an explicit reset is pending; run bootstrap diagnose and finish that reset before apply")
	}
	replacement, replacing, err := ReadWorkerReplacement(path)
	if err != nil {
		return err
	}
	if replacing && (options.ReplaceWorker != replacement.Node || options.ReplaceControlPlane != (replacement.Role == "control-plane")) {
		command := "replace-worker"
		if replacement.Role == "control-plane" {
			command = "replace-control-plane"
		}
		return fmt.Errorf("%s is being replaced; finish it with bareplane bootstrap %s --node %s before other bootstrap work", replacement.Node, command, replacement.Node)
	}
	replaceStage, replaceHost := "", ""
	if options.ReplaceWorker != "" {
		if !exists || state.Completed != len(phases) || (state.Active != "" && state.Active != "health") {
			return errors.New("a worker replacement requires an already completed matching Kubernetes bootstrap")
		}
		if replaceHost, err = replacementHostName(cfg, options.ReplaceWorker, options.ReplaceControlPlane); err != nil {
			return err
		}
		replaceStage = "retire"
		if options.ReplaceControlPlane && !replacing {
			if err := requireRecentSnapshot(path, cfg.Metadata.Name, time.Now()); err != nil {
				return err
			}
		}
		if replacing {
			if replacement.Cluster != cfg.Metadata.Name || replacement.Contract != state.Contract || replacement.Trust != state.Trust {
				return errors.New("the worker replacement record does not match recorded bootstrap progress")
			}
			current, err := readBoundedFile(knownHosts, sshtrust.MaximumKnownHostsSize)
			if err != nil {
				return err
			}
			if trust != state.Trust && !trustChangedOnlyFor([]byte(replacement.KnownHosts), current, replaceHost) {
				return errors.New("SSH trust changed for machines other than the replaced worker; review the rotation before continuing")
			}
			replaceStage = "join"
		}
	}
	if pendingUpgrade, upgrading, err := ReadKubernetesUpgrade(path); err != nil {
		return err
	} else if upgrading && options.KubernetesUpgradeFrom != pendingUpgrade.From {
		return fmt.Errorf("a Kubernetes upgrade from %s is in progress; finish it with bareplane bootstrap kubernetes-upgrade", pendingUpgrade.From)
	}
	upgradeFrom := ""
	if options.KubernetesUpgradeFrom != "" {
		if !exists || state.Completed != len(phases) || (state.Active != "" && state.Active != "health") {
			return errors.New("a Kubernetes upgrade requires an already completed matching bootstrap")
		}
		if state.Contract == contract {
			options.Event(Event{"kubernetes_upgrade", "SKIP", "bootstrap is already bound to the configured Kubernetes version"})
			return nil
		}
		if err := proveKubernetesUpgrade(cfg, options.KubernetesUpgradeFrom, state.Contract); err != nil {
			return err
		}
		stateDir, err := project.InspectBootstrapState(path)
		if err != nil {
			return err
		}
		if err := refuseServingTLSReceipts(stateDir); err != nil {
			return err
		}
		if _, upgrading, _ := ReadKubernetesUpgrade(path); !upgrading {
			if err := requireRecentSnapshot(path, cfg.Metadata.Name, time.Now()); err != nil {
				return err
			}
		}
		upgradeFrom = options.KubernetesUpgradeFrom
	}
	previousCilium := ""
	if options.CiliumUpgrade {
		if !exists || state.Completed != len(phases) || (state.Active != "" && state.Active != "health") {
			return errors.New("a Cilium upgrade requires an already completed matching Kubernetes bootstrap")
		}
		if state.Contract == contract {
			options.Event(Event{"cilium_upgrade", "SKIP", "bootstrap is already bound to the configured Cilium version"})
			return nil
		}
		previousCilium, err = previousCiliumVersion(cfg, state.Contract)
		if err != nil {
			return err
		}
	}
	if exists && (state.Cluster != cfg.Metadata.Name || (state.Contract != contract && previousCilium == "" && upgradeFrom == "") || (state.Trust != trust && replaceStage != "join")) {
		return errors.New("bootstrap progress belongs to different configuration or SSH identities; use explicit recovery, not implicit adoption")
	}
	if !exists {
		state = Progress{Version: 1, Cluster: cfg.Metadata.Name, Contract: contract, Trust: trust}
	}
	stateDir, err := project.InspectBootstrapState(path)
	if err != nil {
		return err
	}
	start := state.Completed
	if options.KubeletServingTLS && (!exists || state.Completed != len(phases) || (state.Active != "" && state.Active != "health")) {
		return errors.New("serving TLS requires an already completed matching Kubernetes bootstrap; it cannot replay cluster formation")
	}
	if options.EtcdSnapshotID != "" && (!exists || state.Completed != len(phases) || (state.Active != "" && state.Active != "health")) {
		return errors.New("an etcd snapshot requires an already completed matching Kubernetes bootstrap")
	}
	if options.EtcdSnapshotID != "" {
		target, err := PrepareSnapshot(path, options.EtcdSnapshotID)
		if err != nil {
			return err
		}
		defer func() {
			// A failed or interrupted snapshot is never kept: it may be partial
			// and still contains Secret data.
			if returnErr != nil {
				_ = os.RemoveAll(target)
			}
		}()
	}
	if options.RecoverCredentials {
		if !exists || state.Completed < 6 {
			return errors.New("kubeconfig recovery requires recorded complete node formation")
		}
		start = 6
	} else if state.Active == "kubeconfig" && state.Completed >= 6 {
		start = 6
	}
	if start == len(phases) {
		start--
	}
	var sequence []int
	for index := start; index < len(phases); index++ {
		sequence = append(sequence, index)
	}
	var retiredKnownHosts []byte
	if upgradeFrom != "" {
		record := KubernetesUpgrade{Version: 1, Cluster: cfg.Metadata.Name, From: upgradeFrom, To: cfg.Spec.Kubernetes.Version, Contract: state.Contract}
		if err := writeKubernetesUpgrade(stateDir, record); err != nil {
			return err
		}
	}
	switch replaceStage {
	case "retire":
		if retiredKnownHosts, err = readBoundedFile(knownHosts, sshtrust.MaximumKnownHostsSize); err != nil {
			return err
		}
	case "join":
		// Prepare, install and join only the reprovisioned worker, then prove
		// the complete cluster with the full health gate.
		sequence = []int{0, 1, 5, 7}
		if options.ReplaceControlPlane {
			// Control planes also need the managed kube-vip manifest before
			// kubeadm joins them; the VIP phase is idempotent on existing members.
			sequence = []int{0, 1, 2, 5, 7}
		}
	}
	for _, index := range sequence {
		if err := ctx.Err(); err != nil {
			return err
		}
		phase := phases[index]
		options.Event(Event{phase, "CHECK", "current local, trust, bundle, and authenticated host prerequisites"})
		current, err := loadConfiguration(path)
		if err != nil {
			return err
		}
		currentBundle, currentContract, err := verifyBundle(path, current)
		if err != nil {
			return err
		}
		if currentBundle != bundle || currentContract != contract {
			return errors.New("bootstrap configuration changed during execution")
		}
		if options.Doctor(bootstrapdoctor.Options{ConfigPath: path, LookPath: options.LookPath, UserHomeDir: bootstrapdoctor.UserHomeDirFunc(options.HomeDir)}).HasFailures() {
			return errors.New("current local bootstrap doctor failed; run bareplane bootstrap doctor")
		}
		currentTrustPath, err := options.ResolveTrust(path)
		if err != nil {
			return err
		}
		if currentTrustPath != knownHosts {
			return errors.New("bootstrap SSH trust path changed")
		}
		currentTrust, err := fileFingerprint(currentTrustPath, sshtrust.MaximumKnownHostsSize)
		if err != nil || currentTrustPath != knownHosts || currentTrust != trust {
			return errors.New("trusted SSH identities changed during bootstrap; stop and review recovery")
		}
		key, err := bootstrappreflight.ResolvePrivateKey(path, current.Spec.Bootstrap.SSH.PrivateKeyFile, options.HomeDir)
		if err != nil {
			return err
		}
		if !safeControllerPath(key) {
			return errors.New("private-key path contains an unsupported OpenSSH expansion")
		}
		request := Request{Phase: phase, BundleDir: bundle, StateDir: stateDir, PrivateKeyFile: key, KnownHostsFile: knownHosts,
			KubeletServingTLS: options.KubeletServingTLS, EtcdSnapshotID: options.EtcdSnapshotID, CiliumUpgradeFrom: previousCilium,
			ReplaceWorker: options.ReplaceWorker, ReplaceStage: replaceStage, ReplaceControlPlane: options.ReplaceControlPlane,
			KubernetesUpgradeFrom: upgradeFrom}
		if replaceStage == "join" && phase != "health" && phase != "api_vip" {
			request.Limit = options.ReplaceWorker
			if phase == "join" {
				request.Limit = primaryControlPlane(current) + "," + options.ReplaceWorker
			}
		}
		if realRunner {
			if err := validateControllerTools(ctx, request, current.Spec.Kubernetes.Version, options.LookPath); err != nil {
				return err
			}
		}
		report := options.Preflight(ctx, bootstrappreflight.Options{ConfigPath: path, UserHomeDir: options.HomeDir,
			ResolveKnownHosts: options.ResolveTrust, Preparation: index == 0, Resume: exists})
		for _, result := range report.Results {
			if result.Status != doctor.StatusPass {
				options.Event(Event{phase, string(result.Status), result.Name + ": " + result.Message})
			}
		}
		if report.HasFailures() {
			return errors.New("authenticated bootstrap preflight failed; inspect reported host prerequisites")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		latest, err := loadConfiguration(path)
		if err != nil {
			return err
		}
		_, latestContract, err := verifyBundle(path, latest)
		if err != nil || latestContract != contract {
			return errors.New("bootstrap inputs changed during authenticated preflight; stop and rerender")
		}
		latestTrust, err := fileFingerprint(knownHosts, sshtrust.MaximumKnownHostsSize)
		if err != nil || latestTrust != trust {
			return errors.New("SSH identities changed during authenticated preflight")
		}
		observed, observedExists, err := ReadProgress(path)
		if err != nil {
			return err
		}
		if observedExists != exists || (exists && observed != state) {
			return errors.New("bootstrap progress changed during execution")
		}
		log, logPath, err := createPhaseLog(stateDir, phase)
		if err != nil {
			return err
		}
		state.Active, state.Log = phase, filepath.Base(logPath)
		if replaceStage != "" {
			// A completed cluster may only record a pending health rerun.
			state.Active = "health"
		}
		if err := saveProgress(path, state); err != nil {
			log.Close()
			return err
		}
		exists = true
		phaseCtx, cancel := context.WithTimeout(ctx, PhaseTimeout)
		request.Log = log
		err = options.Runner(phaseCtx, request)
		contextErr := phaseCtx.Err()
		cancel()
		closeErr := log.Close()
		if err != nil || contextErr != nil || closeErr != nil {
			return &PhaseError{Phase: phase, LogPath: logPath}
		}
		finishedConfig, err := loadConfiguration(path)
		if err != nil {
			return &PhaseError{Phase: phase, LogPath: logPath, Reason: "configuration changed while the phase ran; completion was not recorded"}
		}
		_, finishedContract, bundleErr := verifyBundle(path, finishedConfig)
		finishedTrust, trustErr := fileFingerprint(knownHosts, sshtrust.MaximumKnownHostsSize)
		if bundleErr != nil || finishedContract != contract || trustErr != nil || finishedTrust != trust {
			return &PhaseError{Phase: phase, LogPath: logPath, Reason: "configuration, bundle, or SSH identities changed while the phase ran; completion was not recorded"}
		}
		observed, _, err = ReadProgress(path)
		if err != nil || observed != state {
			return errors.New("bootstrap progress changed while a phase was running")
		}
		if index+1 > state.Completed {
			state.Completed = index + 1
		}
		state.Active = ""
		if err := saveProgress(path, state); err != nil {
			return fmt.Errorf("phase finished but its progress could not be recorded: %w", err)
		}
		options.Event(Event{phase, "PASS", "phase completed and progress recorded"})
	}
	switch replaceStage {
	case "retire":
		record := WorkerReplacement{Version: 1, Cluster: cfg.Metadata.Name, Node: options.ReplaceWorker, Stage: "retired",
			Contract: state.Contract, Trust: state.Trust, KnownHosts: string(retiredKnownHosts)}
		if options.ReplaceControlPlane {
			record.Role = "control-plane"
		}
		if err := retireKubeletTLSReceipts(stateDir, options.ReplaceWorker); err != nil {
			return err
		}
		if err := saveWorkerReplacement(path, record); err != nil {
			return fmt.Errorf("worker retired but its replacement record could not be saved: %w", err)
		}
		options.Event(Event{"replace_worker", "PASS", options.ReplaceWorker + " drained and removed; reprovision it, approve its new host key with bootstrap trust --rotate, then rerun replace-worker"})
	case "join":
		state.Trust = trust
		if err := saveProgress(path, state); err != nil {
			return fmt.Errorf("worker joined but progress could not be rebound to the rotated trust: %w", err)
		}
		if err := removeWorkerReplacement(path); err != nil {
			return err
		}
		options.Event(Event{"replace_worker", "PASS", options.ReplaceWorker + " rejoined; progress rebound to the rotated SSH trust"})
	}
	if upgradeFrom != "" {
		state.Contract = contract
		if err := saveProgress(path, state); err != nil {
			return fmt.Errorf("Kubernetes upgrade finished but its progress could not be rebound: %w", err)
		}
		if err := os.Remove(filepath.Join(stateDir, KubernetesUpgradeFilename)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		options.Event(Event{"kubernetes_upgrade", "PASS", "bootstrap progress rebound from Kubernetes " + upgradeFrom + " to " + cfg.Spec.Kubernetes.Version})
	}
	if previousCilium != "" {
		// Only a verified upgrade and health gate rebind progress to the new
		// Cilium version; every other configuration input was already proven
		// identical by the previous-contract match.
		state.Contract = contract
		if err := saveProgress(path, state); err != nil {
			return fmt.Errorf("Cilium upgrade finished but its progress could not be rebound: %w", err)
		}
		options.Event(Event{"cilium_upgrade", "PASS", "bootstrap progress rebound from Cilium " + previousCilium + " to " + cfg.Spec.Kubernetes.CiliumVersion})
	}
	return nil
}
