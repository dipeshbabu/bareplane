# Kafka

`kafka` installs the reviewed [Strimzi](https://strimzi.io/) 1.3.1 cluster
operator and declares one Bareplane-owned Apache Kafka 4.3.2 cluster in KRaft
mode, with no ZooKeeper. Each node runs as both controller and broker, and
keeps its log directories on a retained claim.

Every `data` profile component is now implemented; the profile still requires
each component's explicit contract. Select Kafka on its own with `spec.kafka`.

## Configuration

```yaml
spec:
  storage:
    strategy: existing-class
    className: data-retained
  kafka:
    replicas: 3        # 1 to 3 combined controller and broker nodes
    storageGiB: 50     # retained volume per node
```

The block selects `kafka`, which depends on `storage`.

**Storage.** The `existing-class` strategy is required, because each node
needs a dynamically provisioned claim. Bareplane does not install or certify
the storage backend.

**Replication.** Bareplane sizes replication from the node count:

| Nodes | Default replication factor | `min.insync.replicas` |
|---|---|---|
| 3 | 3 | 2 (one node can fail without losing `acks=all` writes) |
| 1 or 2 | equal to the node count | 1 |

The internal offsets and transaction topics use the same settings. A
single-node cluster has no redundancy; use it only for development.

**Topics.** Automatic topic creation is off. Declare topics as `KafkaTopic`
resources, and users as `KafkaUser` resources. The entity operator reconciles
both.

**Access.** Clients connect only through the internal TLS listener at
`bareplane-kafka-kafka-bootstrap.data-kafka.svc:9093`, trusting the CA in the
`bareplane-kafka-cluster-ca-cert` Secret. There is no plaintext listener and
no external exposure. Strimzi generates the listener's NetworkPolicy.

## What Argo owns

One Argo Application, `<cluster>-kafka`, owns the `data-kafka` namespace,
which uses the `restricted` Pod Security level. It contains:

- **The operator:** the Strimzi CRDs, RBAC and operator. Every image is pinned
  by digest, the operator offers only the reviewed Kafka 4.3.2, and it builds
  pods under Strimzi's `restricted` security provider.
- **The `combined` KafkaNodePool:** persistent JBOD claims with
  `deleteClaim: false`. KRaft metadata shares the data volume.
- **The `bareplane-kafka` Kafka resource:** Argo reports it healthy when
  Strimzi marks it `Ready`.

Pruning stays disabled. Removing the component from Git never deletes the
cluster or its claims, and the claims survive even an explicit Kafka deletion.

## Recovery

- **Pod or node loss.** Strimzi recreates the broker pod with the same
  identity. The pod re-attaches its retained claim and recovers every
  committed message from its log directories. With three nodes, replicated
  partitions keep serving while one node is away.
- **Off-host disaster recovery.** Not provided. Kafka has no consistent
  snapshot-and-restore equivalent to PostgreSQL's base backup plus WAL.
  Replicate the topics you must keep to a second cluster with Strimzi's
  `KafkaMirrorMaker2`, and treat the claims' storage backend as the durability
  boundary.

## Verification

The `Kafka broker recovery VM` CI job runs on a disposable single-node
cluster:

1. Installs the component through Argo, at the exact pull request revision.
2. Creates a declarative `KafkaTopic`.
3. Produces three messages over TLS with `acks=all`, from a short-lived
   client that trusts only the cluster CA, and consumes them.
4. Deletes the broker pod.
5. Checks that the replacement pod comes back Ready on the **same** claim and
   that every acknowledged message can be consumed again.
6. Confirms that an unchanged refresh keeps the Kafka resource's identity.

The CI storage class is a test-only stand-in backed by pre-created local
volumes. It does not certify a storage backend. Run the same drill against
your own class before you rely on it.
