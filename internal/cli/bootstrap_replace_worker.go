package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/bootstrapapply"
)

const replaceWorkerUsage = "usage: bareplane bootstrap replace-worker --approve <cluster-name> --node <worker> [path]"

// runBootstrapReplaceWorker extracts the worker name and delegates to the
// guarded apply path, which retires the worker on the first run and rejoins
// its reprovisioned machine on the next run.
func runBootstrapReplaceWorker(args []string, stdout, stderr io.Writer, dependencies ...bootstrapapply.Options) int {
	node := ""
	var rest []string
	for index := 0; index < len(args); index++ {
		switch argument := args[index]; {
		case argument == "--node" || argument == "-node":
			if index+1 >= len(args) || node != "" {
				fmt.Fprintln(stderr, replaceWorkerUsage)
				return 2
			}
			node = args[index+1]
			index++
		case strings.HasPrefix(argument, "--node=") || strings.HasPrefix(argument, "-node="):
			if node != "" {
				fmt.Fprintln(stderr, replaceWorkerUsage)
				return 2
			}
			_, node, _ = strings.Cut(argument, "=")
		default:
			rest = append(rest, argument)
		}
	}
	if node == "" || strings.HasPrefix(node, "-") {
		if len(dependencies) > 0 && dependencies[0].ReplaceControlPlane {
			fmt.Fprintln(stderr, strings.Replace(replaceWorkerUsage, "replace-worker", "replace-control-plane", 1))
			return 2
		}
		fmt.Fprintln(stderr, replaceWorkerUsage)
		return 2
	}
	options := bootstrapapply.Options{}
	if len(dependencies) > 0 {
		options = dependencies[0]
	}
	options.ReplaceWorker = node
	return runBootstrapApply(rest, stdout, stderr, options)
}

// runBootstrapReplaceControlPlane is the control-plane variant: it also
// removes and re-adds exactly one stacked etcd member.
func runBootstrapReplaceControlPlane(args []string, stdout, stderr io.Writer, dependencies ...bootstrapapply.Options) int {
	options := bootstrapapply.Options{}
	if len(dependencies) > 0 {
		options = dependencies[0]
	}
	options.ReplaceControlPlane = true
	return runBootstrapReplaceWorker(args, stdout, stderr, options)
}
