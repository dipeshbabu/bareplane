# Etcd snapshots

Take a verified snapshot of a completed Bareplane cluster from the original
Linux/WSL controller:

```bash
bareplane bootstrap render bareplane.yaml
bareplane bootstrap etcd-snapshot --approve homelab bareplane.yaml
```

The approval must match `metadata.name` exactly. The command uses the same
checks as other bootstrap maintenance:

- the bootstrap operation lock
- completed, matching bootstrap progress
- unchanged configuration, bundle and SSH trust
- controller toolchain and authenticated host preflight
- private phase logs

It then re-verifies primary ownership, the joined topology and full cluster
health before reading etcd.

## What it does

On the first control plane, Bareplane:

1. Confirms the running etcd static pod uses exactly the image kubeadm pins
   for the configured Kubernetes version.
2. Mounts that image read-only with containerd's `ctr` and uses its
   `etcdctl` and `etcdutl`. Nothing is installed on the node.
3. Saves a snapshot from the local member into a root-only work directory,
   `/var/lib/bareplane/etcd-snapshot`. Nothing is written into
   `/var/lib/etcd`.
4. Checks the snapshot with `etcdutl snapshot status`, then restores it
   offline into a throwaway single-member data directory to prove it is
   restorable.
5. Fetches it to the controller with checksum validation and always removes
   every node copy and the image mount, including after a failure.

The controller stores it owner-only under
`.bareplane/state/bootstrap/etcd-snapshots/<id>/`:

- `snapshot.db` is the snapshot.
- `snapshot.json` is non-secret metadata: cluster, member, Kubernetes
  version, etcd image, CA fingerprint, SHA-256, size, revision, key count,
  etcd hash, and that the restore check passed.

Before reporting success, Bareplane re-reads the file and checks its size and
SHA-256 against the metadata. A failed or interrupted attempt deletes its
directory; partial snapshots are never kept. Snapshots never change bootstrap
progress.

## Handling snapshots

A snapshot contains every Kubernetes Secret and service-account signing input
stored in etcd, in plain form unless you configured API server encryption at
rest. Treat it like the cluster CA private key:

- Keep it out of Git and the GitOps repository.
- Copy it off-host only to encrypted, access-controlled storage, and verify
  the SHA-256 after copying.
- Delete old snapshots under a retention policy you choose. Bareplane does
  not prune them.

## Restore

CI proves restorability on disposable VMs. It snapshots a real three-member
cluster and restores the snapshot into a new single-member etcd on loopback.
The restored etcd contains an object created before the snapshot and not one
created after it, while the live cluster stays healthy.

Bareplane does not yet restore over an existing cluster. Replacing a live
control plane's etcd data destroys newer state and requires stopping every API
server and rebuilding the member list, so it needs its own guarded workflow.
Until then, follow the upstream
[etcd disaster recovery](https://etcd.io/docs/v3.6/op-guide/recovery/) and
[Kubernetes etcd restore](https://kubernetes.io/docs/tasks/administer-cluster/configure-upgrade-etcd/#restoring-an-etcd-cluster)
procedures with a verified snapshot.
