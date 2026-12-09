# ClickHouse

`clickhouse` runs the reviewed [ClickHouse](https://clickhouse.com/) LTS
26.8.59.11 as a single server, with native backups to an off-host,
S3-compatible bucket. It is an optional data service, outside the
[`data` profile](data-profile.md).

## Configuration

```yaml
spec:
  storage:
    strategy: existing-class
    className: data-retained
  clickhouse:
    storageGiB: 100
    authSecret: clickhouse-auth           # key: password
    backup:
      endpointURL: https://s3.example.com
      bucket: lab-clickhouse-backups
      credentialsSecret: clickhouse-backup-s3   # ACCESS_KEY_ID, ACCESS_SECRET_KEY
      caSecret:                                 # optional, for a private CA
        name: clickhouse-backup-ca
        key: ca.crt
```

The block selects `clickhouse`, which depends on `storage`. Before handoff,
create the `data-clickhouse` namespace and its Secrets. Git holds only their
names.

**How credentials reach the server.** The server reads the `default` user's
password and the backup keys from Secret-backed environment variables through
ClickHouse's `from_env` configuration, so no value appears in Git or in the
rendered payload. The image's entrypoint is bypassed because it would rewrite
`/etc` for its own password variables; the root filesystem stays read-only.

## Backups and recovery

- **Off-host backup.** A `backups_s3` disk of type `s3_plain` points at
  `<endpoint>/<bucket>/<cluster>/clickhouse/`. `s3_plain` stores plain object
  paths, so a backup restores from the bucket alone, without this server's
  local metadata.
- **Schedule.** The `bareplane-clickhouse-backup` CronJob runs daily at 02:00
  UTC:

  ```sql
  BACKUP ALL EXCEPT DATABASES system, INFORMATION_SCHEMA, information_schema
  TO Disk('backups_s3', 'daily/<UTC timestamp>')
  ```

  Credentials stay in the disk definition, so they never appear in query text
  or in `system.query_log`. Manage retention with a lifecycle rule on the
  bucket.
- **Restore.** Run, for example:

  ```sql
  RESTORE TABLE db.table FROM Disk('backups_s3', 'daily/<timestamp>')
  ```

  `RESTORE ALL` restores everything.
- **Pod or node loss.** The StatefulSet keeps its claim when deleted or
  scaled, and a replacement pod re-attaches it.

## Access

The HTTP interface is at `bareplane-clickhouse.data-clickhouse.svc:8123` and
the native one at port `9000`. Both require the password. A NetworkPolicy
admits only namespaces labelled `bareplane.io/clickhouse-client: "true"`.
TLS is not configured, so keep the traffic inside the cluster.

## Verification

The `ClickHouse backup and restore VM` CI job runs on a disposable cluster:

1. Checks that an unauthenticated query is refused.
2. Writes 1,000 rows.
3. Runs the shipped CronJob once, and checks that the backup lands in a
   private-CA TLS object store.
4. Drops the table, restores it from the bucket, and checks every row.
5. Deletes the pod, then checks that the data is still there on the same
   claim.
6. Confirms that an unchanged refresh keeps the StatefulSet's identity.
