package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/upgradeplan"
)

const upgradeUsage = `Usage:
  bareplane upgrade plan [path]

Commands:
  plan  Read the live cluster and print a version-skew checked upgrade plan
`

func runUpgrade(args []string, stdout, stderr io.Writer, readers ...upgradeplan.Reader) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, upgradeUsage)
		return 0
	}
	switch strings.ToLower(args[0]) {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, upgradeUsage)
		return 0
	case "plan":
		var reader upgradeplan.Reader
		if len(readers) > 0 {
			reader = readers[0]
		}
		return runUpgradePlan(args[1:], stdout, stderr, reader)
	default:
		fmt.Fprintf(stderr, "unknown upgrade command %q\n\n%s", args[0], upgradeUsage)
		return 2
	}
}

func runUpgradePlan(args []string, stdout, stderr io.Writer, reader upgradeplan.Reader) int {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		fmt.Fprintln(stderr, "usage: bareplane upgrade plan [path]")
		return 2
	}
	path := "bareplane.yaml"
	if len(args) == 1 {
		path = args[0]
	}
	plan, err := upgradeplan.Inspect(context.Background(), path, reader)
	var refusal *upgradeplan.Refusal
	if errors.As(err, &refusal) {
		fmt.Fprintln(stderr, "upgrade plan: refused")
		for _, reason := range refusal.Reasons {
			fmt.Fprintf(stderr, "  - %s\n", reason)
		}
		fmt.Fprintln(stderr, "No changes were made.")
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "upgrade plan %s: %v\n", path, err)
		return 1
	}
	fmt.Fprintf(stdout, "current: %s\n", plan.Current)
	fmt.Fprintf(stdout, "target: %s\n", plan.Target)
	fmt.Fprintf(stdout, "change: %s\n", plan.Kind)
	if plan.Kind == upgradeplan.KindNone {
		fmt.Fprintln(stdout, "The cluster already runs the configured Kubernetes version. No changes were made.")
		return 0
	}
	fmt.Fprintln(stdout, "sequence:")
	for i, step := range plan.Steps {
		fmt.Fprintf(stdout, "  %d. %s\n", i+1, step)
	}
	fmt.Fprintln(stdout, "This is a read-only plan. Run it with 'bareplane bootstrap kubernetes-upgrade'; do not re-run bootstrap apply to upgrade. No changes were made.")
	return 0
}
