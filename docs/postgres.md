# PostgreSQL

`postgres` is the first implemented data component. It installs the reviewed
[CloudNativePG](https://cloudnative-pg.io/) 1.30.2 operator and the
[Barman Cloud Plugin](https://cloudnative-pg.io/plugin-barman-cloud/docs/intro/)
0.16.0, then declares one Bareplane-owned PostgreSQL 18 cluster that
continuously archives WAL and takes daily base backups to an off-host,
S3-compatible bucket.

Every `data` profile component is now implemented; the profile still requires
each component's explicit contract. Select Postgres on its own with `spec.postgres`.

## Configuration

```yaml
spec:
  storage:
    strategy: existing-class
    className: data-retained
  postgres:
    instances: 3          # 1 to 3; one primary and streaming replicas
    storageGiB: 20        # per-instance volume
    backup:
      endpointURL: https://s3.example.com
      bucket: lab-postgres-backups
      credentialsSecret: postgres-backup-s3
      caSecret:            # optional, for a private CA
        name: postgres-backup-ca
        key: ca.crt
      retentionDays: 30
```

The block selects `postgres`, which depends on `storage` and `cert-manager`.
The plugin's internal TLS certificates come from cert-manager.

**Storage.** The `existing-class` strategy is required. CloudNativePG creates
one claim per instance, replica and restore, so it needs a class that
provisions volumes dynamically. Retained static local volumes cannot back it.
Bareplane does not install or certify the storage backend.

**Backups.** Objects are written below `s3://<bucket>/<cluster name>/`, so one
bucket can serve several clusters without mixing WAL timelines. The bucket
must be off-host: keep it outside the cluster's storage failure domain.

**Credentials.** Git holds only references, never values. Before handoff,
create the credential Secret in the `data-postgres` namespace with the keys
`ACCESS_KEY_ID` and `ACCESS_SECRET_KEY`, either by hand or through the
[SOPS](sops.md) or [Vault](vault.md) integration. Grant the key access only to
this bucket prefix. If the endpoint uses a private CA, create `caSecret` the
same way.

## What Argo owns

One Argo Application, `<cluster>-postgres`, owns three things:

- **`cnpg-system`:** the operator, the plugin, their CRDs and RBAC, and the
  plugin's cert-manager Issuer and Certificates. Every image is pinned by
  digest.
- **`data-postgres`:** a namespace with the `restricted` Pod Security level,
  the `bareplane-postgres-backup` ObjectStore, and the `bareplane-postgres`
  Cluster. The Cluster uses the plugin as its WAL archiver.
- **`bareplane-postgres-daily`:** a ScheduledBackup that runs daily at 03:00
  UTC. It also takes one backup as soon as it is created.

The operator injects its own webhook CA bundle at runtime, and Argo ignores
only those fields. The Application asks Argo to diff server-side, through the
operator's mutating webhook, so fields the operator fills in by default are not reported
as drift. Argo reports the Cluster healthy only in CloudNativePG's
`Cluster in healthy state` phase. Pruning stays disabled, so removing the
component from Git never deletes the database or its volumes.

## Restore

A restore always creates a **new** Cluster from the object store. It never
rewrites the running cluster or its archive. Review
[`examples/postgres-recovery.yaml`](../examples/postgres-recovery.yaml),
adjust the storage class and size, and optionally set a `recoveryTarget` for
point-in-time recovery. Then apply it:

```sh
kubectl apply -f examples/postgres-recovery.yaml
kubectl -n data-postgres get cluster bareplane-postgres-restore -w
```

The restored cluster replays the latest base backup and then the archived
WAL. Verify the data, then switch clients to it.

- **Archiving after restore:** the example does not archive WAL. To start, add
  the plugin with a **different** `serverName`. Two clusters must never write
  to the same prefix.
- **Making it permanent:** to make the restored cluster the Git-owned
  `bareplane-postgres` again, rename it through a reviewed migration. Do not
  edit the live object.

## Verification

The `Postgres backup and restore VM` CI job runs on a disposable single-node
cluster:

1. Installs cert-manager and this component through Argo, at the exact pull
   request revision.
2. Points the backup at an S3-compatible endpoint that is served over TLS from
   a private CA.
3. Waits for the two-instance Cluster to become healthy and the immediate base
   backup to complete.
4. Writes a row after that backup and forces a WAL switch.
5. Applies `examples/postgres-recovery.yaml` unchanged and checks that the
   restored cluster contains the row.
6. Confirms that an unchanged refresh keeps the Cluster's identity.

The CI storage class is a test-only stand-in backed by pre-created local
volumes. It proves the database contract, not any storage backend's
durability. Run the same drill against your own class and bucket before you
rely on it.

## Limits

- **One Bareplane-owned cluster.** Create application databases and roles in
  it with CloudNativePG `Database` resources, or define further Clusters in
  your own GitOps paths.
- **Fixed schedule.** Backups run daily at 03:00 UTC, and you set retention in
  days.
- **Upgrades.** Plan operator, plugin and PostgreSQL image upgrades with
  [`bareplane gitops plan`](gitops-upgrades.md). Major PostgreSQL version
  upgrades are not automated.
