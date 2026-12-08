package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/dipeshbabu/bareplane/internal/bootstrapapply"
	"github.com/dipeshbabu/bareplane/internal/upgradeplan"
)

const kubernetesUpgradeUsage = "usage: bareplane bootstrap kubernetes-upgrade --approve <cluster-name> [path]"

// runBootstrapKubernetesUpgrade reads the running version through the same
// read-only skew policy as `upgrade plan`, or resumes a recorded upgrade, and
// hands the proven previous version to the guarded apply path.
func runBootstrapKubernetesUpgrade(args []string, stdout, stderr io.Writer, reader upgradeplan.Reader, dependencies ...bootstrapapply.Options) int {
	flags := flag.NewFlagSet("bootstrap kubernetes-upgrade", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	approval := flags.String("approve", "", "exact cluster name")
	flags.Bool("check", false, "unsupported")
	if err := flags.Parse(args); err != nil || flags.NArg() > 1 || *approval == "" {
		fmt.Fprintln(stderr, kubernetesUpgradeUsage)
		return 2
	}
	path := "bareplane.yaml"
	if flags.NArg() == 1 {
		path = flags.Arg(0)
	}
	from := ""
	if record, pending, err := bootstrapapply.ReadKubernetesUpgrade(path); err != nil {
		fmt.Fprintf(stderr, "bootstrap kubernetes-upgrade: %v\n", err)
		return 1
	} else if pending {
		from = record.From
		fmt.Fprintf(stdout, "resuming the Kubernetes upgrade from %s to %s\n", record.From, record.To)
	} else {
		plan, err := upgradeplan.Inspect(context.Background(), path, reader)
		var refusal *upgradeplan.Refusal
		if errors.As(err, &refusal) {
			fmt.Fprintln(stderr, "bootstrap kubernetes-upgrade: refused")
			for _, reason := range refusal.Reasons {
				fmt.Fprintf(stderr, "  - %s\n", reason)
			}
			return 1
		}
		if err != nil {
			fmt.Fprintf(stderr, "bootstrap kubernetes-upgrade: %v\n", err)
			return 1
		}
		from = plan.Current
		fmt.Fprintf(stdout, "planned %s upgrade from %s to %s\n", plan.Kind, plan.Current, plan.Target)
	}
	options := bootstrapapply.Options{}
	if len(dependencies) > 0 {
		options = dependencies[0]
	}
	options.KubernetesUpgradeFrom = from
	return runBootstrapApply(args, stdout, stderr, options)
}
