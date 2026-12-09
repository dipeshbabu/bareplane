# Redis-compatible cache (Valkey)

`redis` runs [Valkey](https://valkey.io/) 9.2.1. Valkey is the BSD-licensed,
protocol-compatible continuation of Redis, so Redis clients and `redis-cli`
work unchanged. Bareplane chose it over Redis 8, whose licence is
AGPL/RSAL/SSPL.

It is an optional data service, outside the [`data` profile](data-profile.md).

## Configuration

```yaml
spec:
  storage:
    strategy: existing-class
    className: data-retained
  redis:
    storageGiB: 8
    authSecret: valkey-auth
```

The block selects `redis`, which depends on `storage`.

**Credentials.** Before handoff, create the `data-redis` namespace and the
Secret in it. Its key `auth.conf` holds a single line, `requirepass
<password>`. Valkey reads it as an included configuration file, so the
password never appears in Git, in process arguments or in the rendered
payload.

## Durability and recovery

- **Persistence.** Every write goes to the append-only file on a claim from
  the existing class, which is fsynced once per second. RDB snapshots are off.
  The memory policy is `noeviction`, so Valkey refuses writes rather than
  silently dropping data.
- **Durable acknowledgement.** A client that needs a write to be on disk
  before it continues calls `WAITAOF 1 0 <timeout>`. The CI drill does this.
- **Pod or node loss.** The StatefulSet's claim retention policy keeps the
  claim when the StatefulSet is deleted or scaled. A replacement pod
  re-attaches the claim and replays the append-only file.
- **Off-host backup and replication.** Not provided. This is a single
  primary. Copy `appendonlydir` off-host yourself if the cache holds data you
  cannot rebuild.

## Access

Clients connect to `bareplane-redis.data-redis.svc:6379` with the password. A
NetworkPolicy admits only pods in namespaces labelled
`bareplane.io/redis-client: "true"`. TLS is not configured, so keep the
traffic inside the cluster.

## What Argo owns

One Argo Application, `<cluster>-redis`, owns the `data-redis` namespace,
which uses the `restricted` Pod Security level. It contains:

- **Configuration:** the `valkey.conf` ConfigMap.
- **Access:** the Service and the client NetworkPolicy.
- **The StatefulSet:** one replica of the digest-pinned image. It runs as the
  non-root `valkey` user with a read-only root filesystem and no
  capabilities, and restarts when its configuration changes.

## Verification

The `Redis-compatible Valkey VM` CI job runs on a disposable cluster:

1. Installs the component through Argo.
2. Checks that an unauthenticated write is refused.
3. Writes 200 keys and confirms with `WAITAOF` that they are fsynced to the
   append-only file.
4. Deletes the pod, then checks that its replacement comes back on the
   **same** claim with every key intact.
5. Confirms that an unchanged refresh keeps the StatefulSet's identity.
