package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/dipeshbabu/bareplane/internal/bootstrapapply"
)

const bootstrapApplyUsage = "usage: bareplane bootstrap apply --approve <cluster-name> [path]"

func runBootstrapApply(args []string, stdout, stderr io.Writer, dependencies ...bootstrapapply.Options) int {
	options := bootstrapapply.Options{}
	if len(dependencies) > 0 {
		options = dependencies[0]
	}
	command := "apply"
	if options.KubernetesUpgradeFrom != "" {
		command = "kubernetes-upgrade"
	} else if options.ReplaceWorker != "" && options.ReplaceControlPlane {
		command = "replace-control-plane"
	} else if options.ReplaceWorker != "" {
		command = "replace-worker"
	} else if options.CiliumUpgrade {
		command = "cilium-upgrade"
	} else if options.EtcdSnapshotID != "" {
		command = "etcd-snapshot"
	} else if options.KubeletServingTLS {
		command = "kubelet-tls"
	} else if options.RecoverCredentials {
		command = "recover-kubeconfig"
	}
	usage := "usage: bareplane bootstrap " + command + " --approve <cluster-name> [path]"
	flags := flag.NewFlagSet("bootstrap "+command, flag.ContinueOnError)
	// Invalid raw arguments can contain accidental credentials; print only the
	// closed command contract, never the rejected value.
	flags.SetOutput(io.Discard)
	approval := flags.String("approve", "", "exact cluster name")
	check := flags.Bool("check", false, "unsupported for kubeadm and health workloads")
	if err := flags.Parse(args); err != nil || flags.NArg() > 1 || (*approval == "" && !*check) {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	options.ConfigPath = "bareplane.yaml"
	if flags.NArg() == 1 {
		options.ConfigPath = flags.Arg(0)
	}
	options.Approval, options.Check = *approval, *check
	options.Event = func(event bootstrapapply.Event) {
		fmt.Fprintf(stdout, "%-5s %-22s %s\n", strings.ToUpper(event.Status), event.Phase, event.Message)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := bootstrapapply.Apply(ctx, options); err != nil {
		fmt.Fprintf(stderr, "bootstrap %s: %v\n", command, err)
		if errors.Is(err, bootstrapapply.ErrCheckUnsupported) {
			return 2
		}
		var phaseError *bootstrapapply.PhaseError
		if errors.As(err, &phaseError) {
			fmt.Fprintf(stderr, "After inspecting recovery state, retry: bareplane bootstrap %s --approve %s %s\n", command, shellQuote(*approval), shellQuote(options.ConfigPath))
		}
		return 1
	}
	if options.KubernetesUpgradeFrom != "" {
		fmt.Fprintln(stdout, "every node runs the configured Kubernetes version and cluster health is verified")
	} else if options.ReplaceWorker != "" {
		if _, pending, err := bootstrapapply.ReadWorkerReplacement(options.ConfigPath); err == nil && pending {
			fmt.Fprintf(stdout, "%s retired. Reprovision the machine with the same name and address, run 'bareplane bootstrap trust --rotate', then rerun this command to rejoin it.\n", options.ReplaceWorker)
		} else {
			fmt.Fprintf(stdout, "%s rejoined and cluster health is verified\n", options.ReplaceWorker)
		}
	} else if options.CiliumUpgrade {
		fmt.Fprintln(stdout, "bootstrap-owned Cilium matches the configured reviewed version and cluster health is verified")
	} else if options.EtcdSnapshotID != "" {
		record, err := bootstrapapply.VerifySnapshot(options.ConfigPath, *approval, options.EtcdSnapshotID)
		if err != nil {
			fmt.Fprintf(stderr, "bootstrap etcd-snapshot: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "snapshot: %s\n", record.Path)
		fmt.Fprintf(stdout, "sha256: %s\n", record.SHA256)
		fmt.Fprintf(stdout, "revision: %s\n", record.Revision)
		fmt.Fprintf(stdout, "keys: %s\n", record.TotalKeys)
		fmt.Fprintln(stdout, "etcd snapshot verified, restore-checked and stored owner-only; it contains every Kubernetes Secret, so copy it off-host only to encrypted, access-controlled storage")
	} else if options.KubeletServingTLS {
		fmt.Fprintln(stdout, "inventory-bound kubelet serving TLS and cluster health verified; private keys remain on their owners")
	} else if options.RecoverCredentials {
		fmt.Fprintln(stdout, "private project kubeconfig recovered and cluster health verified")
	} else {
		fmt.Fprintln(stdout, "bootstrap cluster is healthy; private progress and kubeconfig are ready")
	}
	return 0
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
