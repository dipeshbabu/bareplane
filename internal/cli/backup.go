package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/dipeshbabu/bareplane/internal/statebackup"
)

const backupUsage = `Usage:
  bareplane backup create --output <directory> [path]
  bareplane backup verify <archive>
  bareplane backup restore --approve <cluster-name> <archive> <new-project-directory>

Commands:
  create   Archive configuration, Terraform state and bootstrap ownership records
  verify   Check every archive member against its manifest without writing
  restore  Recreate a project from a verified archive into an empty directory
`

func runBackup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, backupUsage)
		return 0
	}
	switch strings.ToLower(args[0]) {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, backupUsage)
		return 0
	case "create":
		return runBackupCreate(args[1:], stdout, stderr, time.Now)
	case "verify":
		return runBackupVerify(args[1:], stdout, stderr)
	case "restore":
		return runBackupRestore(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown backup command %q\n\n%s", args[0], backupUsage)
		return 2
	}
}

func runBackupCreate(args []string, stdout, stderr io.Writer, now func() time.Time) int {
	flags := flag.NewFlagSet("backup create", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	output := flags.String("output", "", "existing directory outside .bareplane")
	if err := flags.Parse(args); err != nil || flags.NArg() > 1 || *output == "" {
		fmt.Fprintln(stderr, "usage: bareplane backup create --output <directory> [path]")
		return 2
	}
	path := "bareplane.yaml"
	if flags.NArg() == 1 {
		path = flags.Arg(0)
	}
	result, err := statebackup.Create(path, *output, now())
	if err != nil {
		fmt.Fprintf(stderr, "backup create: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "archive: %s\n", result.Path)
	fmt.Fprintf(stdout, "cluster: %s\n", result.Manifest.Cluster)
	fmt.Fprintf(stdout, "files: %d\n", len(result.Manifest.Files))
	fmt.Fprintf(stdout, "digest: %s\n", result.Manifest.Digest)
	fmt.Fprintln(stdout, "The archive contains credentials (Terraform state, private kubeconfig, SSH trust). Store it encrypted and off-host; the SSH private key and etcd snapshots are not included.")
	return 0
}

func runBackupVerify(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "usage: bareplane backup verify <archive>")
		return 2
	}
	manifest, err := statebackup.Verify(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "backup verify: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "cluster: %s\ncreated: %s\nfiles: %d\ndigest: %s\n", manifest.Cluster, manifest.Created, len(manifest.Files), manifest.Digest)
	fmt.Fprintln(stdout, "Every member matches the manifest. Nothing was written.")
	return 0
}

func runBackupRestore(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("backup restore", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	approval := flags.String("approve", "", "exact archived cluster name")
	if err := flags.Parse(args); err != nil || flags.NArg() != 2 || *approval == "" {
		fmt.Fprintln(stderr, "usage: bareplane backup restore --approve <cluster-name> <archive> <new-project-directory>")
		return 2
	}
	manifest, configPath, err := statebackup.Restore(flags.Arg(0), flags.Arg(1), *approval)
	if err != nil {
		fmt.Fprintf(stderr, "backup restore: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "restored: %s (%d files, cluster %s)\n", configPath, len(manifest.Files), manifest.Cluster)
	fmt.Fprintln(stdout, "Next: place the SSH private key at the configured path, run 'bareplane render' and 'bareplane bootstrap render', then 'bareplane status' and 'bareplane bootstrap diagnose'.")
	return 0
}
