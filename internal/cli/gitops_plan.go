package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dipeshbabu/bareplane/internal/config"
	"github.com/dipeshbabu/bareplane/internal/gitopsplan"
	"github.com/dipeshbabu/bareplane/internal/platform"
	"github.com/dipeshbabu/bareplane/internal/project"
	gitopsrender "github.com/dipeshbabu/bareplane/internal/render/gitops"
)

func runGitOpsPlan(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		fmt.Fprintln(stderr, "usage: bareplane gitops plan [path]")
		return 2
	}
	configPath := "bareplane.yaml"
	if len(args) == 1 {
		configPath = args[0]
	}
	file, err := os.Open(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "gitops plan: open configuration: %v\n", err)
		return 1
	}
	cfg, loadErr := config.Load(file)
	if err := errors.Join(loadErr, file.Close()); err != nil {
		fmt.Fprintf(stderr, "gitops plan: load configuration: %v\n", err)
		return 1
	}
	next, err := gitopsrender.Render(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "gitops plan: %v\n", err)
		return 1
	}
	previous, exists, err := project.ReadGitOpsExport(configPath, cfg.Metadata.Name)
	if err != nil {
		fmt.Fprintf(stderr, "gitops plan: %v\n", err)
		return 1
	}
	registry, err := platform.Builtin()
	if err != nil {
		fmt.Fprintf(stderr, "gitops plan: %v\n", err)
		return 1
	}
	plan := gitopsplan.Diff(previous, next, registry.BaseWaves())
	if !exists {
		fmt.Fprintln(stdout, "previous export: none; every file is new")
	}
	if plan.Unchanged() {
		fmt.Fprintln(stdout, "The current renderer produces the existing export unchanged. Nothing to publish.")
		return 0
	}
	for _, component := range plan.Components {
		fmt.Fprintf(stdout, "%s: %d added, %d changed, %d removed", component.Name, len(component.Added), len(component.Changed), len(component.Removed))
		if component.CRDsChanged {
			fmt.Fprint(stdout, " (CRDs change; review and sync first)")
		}
		fmt.Fprintln(stdout)
		for _, change := range component.Versions {
			fmt.Fprintf(stdout, "  %s %s: %s -> %s\n", change.Direction, change.Image, change.From, change.To)
		}
	}
	for _, warning := range plan.Warnings {
		fmt.Fprintf(stdout, "WARN %s\n", warning)
	}
	if len(plan.Refusals) > 0 {
		for _, refusal := range plan.Refusals {
			fmt.Fprintf(stderr, "REFUSED %s\n", refusal)
		}
		fmt.Fprintln(stderr, "Do not publish this export. No files, Git history or cluster state were changed.")
		return 1
	}
	fmt.Fprintln(stdout, "Supported. Next: 'bareplane gitops render', copy the export to a branch of your repository checkout, review the diff, and merge it yourself. Roll back by reverting that commit. Bareplane does not commit, push or sync.")
	return 0
}
