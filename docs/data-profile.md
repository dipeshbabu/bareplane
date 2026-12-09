# Data profile

`profiles: [data]` resolves the data platform as one coherent graph:

| Component | Role | Recovery story |
|---|---|---|
| [`postgres`](postgres.md) | CloudNativePG database | WAL archiving and base backups to an off-host bucket, plus a tested restore |
| [`kafka`](kafka.md) | Strimzi KRaft event log | Retained claims and replication; MirrorMaker 2 for off-host copies |
| [`trino`](trino.md) | SQL over the Postgres catalog | Stateless; durable data stays in Postgres |
| [`spark`](spark.md) | Native batch processing | Stateless; applications write to durable systems |
| [`airflow`](airflow.md) | Workflow orchestration | Metadata in Postgres, covered by its backups |

The profile also pulls in `storage` (the `existing-class` contract) and
`cert-manager`, which the Barman Cloud Plugin uses.

Optional data services are not part of the profile. [Redis-compatible
Valkey](redis.md) and [ClickHouse](clickhouse.md) and [Flink](flink.md) are implemented; Superset
stays unavailable until each is implemented with its own storage and recovery story.

## Configuration

Selecting the profile does not invent configuration. Every component keeps
its explicit contract, and rendering refuses the profile while any contract is
missing:

```yaml
spec:
  profiles: [data]
  certificates: { issuers: [...] }
  storage: { strategy: existing-class, className: data-retained }
  postgres: { instances: 3, storageGiB: 50, backup: { ... } }
  kafka: { replicas: 3, storageGiB: 100 }
  trino: { workers: 2, postgresCredentialsSecret: trino-postgres }
  spark: { quota: { cpu: 16, memoryGiB: 64 } }
  airflow: { runtimeSecret: airflow-runtime }
```

[`examples/data-profile-fixture.yaml`](../examples/data-profile-fixture.yaml)
is a complete example. Create each component's pre-handoff Secrets as its
page describes. Argo applies the components in dependency order: cert-manager
and storage first, then Postgres and Kafka, then Trino, Spark and Airflow.

## Sizing

A single node needs about 4 vCPUs and 12 GiB of memory for the profile with
the example's minimal sizes. Production sizing follows each component's page.
Plan for at least three nodes if you want Postgres replicas and Kafka
replication to survive a node loss.

## Verification

Two checks back the profile:

- **Coherence (Go test).** The profile must render byte-identical payloads to
  each component's own verified fixture, so it cannot drift from what the
  per-component CI drills proved. It must also refuse to render when any
  contract is missing.
- **Convergence (`Data profile convergence VM` CI job).** One disposable
  4-vCPU node runs the whole profile together through Argo, and checks:
  - cert-manager, Postgres, Kafka, Spark, Trino and Airflow are all `Synced`
    and `Healthy` at the same time;
  - a Kafka topic becomes ready;
  - SparkPi succeeds;
  - an Airflow task writes a row into Postgres through an Airflow Connection,
    and Trino reads that row back through its catalog.

The CI storage class and S3 endpoint are disposable stand-ins. Certifying a
real storage class and backup bucket for the profile still requires running
the drills against them, which is tracked by #76.
