# Local state backup and controller recovery

Bareplane keeps the ownership records it needs to operate a cluster on the
controller, under `.bareplane/state/`:

- Terraform state
- bootstrap progress
- pinned SSH host keys
- the private kubeconfig and CA-bound receipts
- GitOps handoff records

Losing the controller without these records means Bareplane will refuse to
adopt the cluster again. That refusal is by design: matching names alone never
establish ownership. Back the records up.

## Create a backup

```bash
bareplane backup create --output /secure/backups bareplane.yaml
```

The command takes the Terraform and bootstrap operation locks, so no
workflow can change state while it is archived. It writes a new owner-only
`bareplane-state-<cluster>-<UTC time>.tar.gz` and never replaces an existing
archive. The output directory must exist and be outside the project's
`.bareplane/`.

The archive contains the configuration and every regular file under
`.bareplane/state/`, except:

- operation locks
- private phase logs (`bootstrap/logs`)
- Ansible scratch space (`bootstrap/ansible-local`)
- etcd snapshots (`bootstrap/etcd-snapshots`), which are large; copy those
  separately, see [etcd snapshots](etcd-backup.md)

Links and special files are refused rather than followed.

The first member is a manifest. It lists each file's size and SHA-256 and a
digest over the whole set. Bareplane re-reads and verifies the written archive
before publishing it.

**The archive contains credentials**: Terraform state may hold provider
secrets, and the private kubeconfig has cluster-admin access. Encrypt it and
store it off-host with access control. The SSH private key referenced by the
configuration is never included. Back it up through your own key management.

## Know when it is stale

`bareplane status` reports `local-state-backup`:

- `none recorded` means no backup has been taken from this controller.
- `current` means state is byte-identical to the last archive.
- `stale` means state changed afterward, for example after a Terraform
  apply, bootstrap, upgrade or trust rotation. Take a new backup.

The check compares digests only and prints no state contents.

## Verify a backup

```bash
bareplane backup verify /secure/backups/bareplane-state-homelab-20261208T120000Z.tar.gz
```

Verification reads the whole archive without writing anything. It refuses:

- a missing or extra member
- changed content
- a non-regular member
- an absolute path or a `..` path
- a manifest whose digest does not match

## Recover a lost controller

On a new supported Linux/WSL controller with the pinned toolchain:

```bash
bareplane backup restore --approve homelab \
  /secure/backups/bareplane-state-homelab-20261208T120000Z.tar.gz ./homelab
```

Restore verifies the archive first and requires the exact archived cluster
name. It writes only into a new or empty directory, with owner-only
permissions. It never merges into or overwrites an existing project; if it
stops partway, remove the partial directory before retrying.

Then:

1. Put the SSH private key at the path the configuration references, with
   `0600` permissions.
2. Run `bareplane render` and `bareplane bootstrap render` to recreate the
   generated outputs, which are not backed up because they are reproducible.
3. Run `bareplane status`, then `bareplane bootstrap diagnose`, to confirm
   progress, trust and the operation lock state.
4. Run `bareplane upgrade plan` or `bareplane bootstrap apply --approve
   homelab` to perform a health-only rerun and prove the restored credential
   works.

If the restored state is older than the cluster, for example when Terraform or
bootstrap ran after the archive was taken, Bareplane refuses mismatched
progress or plans rather than guessing. Use the newest current backup.
