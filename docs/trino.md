# Trino

`trino` runs the reviewed [Trino](https://trino.io/) 484 distributed SQL
engine: one coordinator plus 0 to 8 workers. It queries the Bareplane
[PostgreSQL](postgres.md) database through a `postgresql` catalog, and
includes the built-in `tpch` catalog for smoke tests.

## Configuration

```yaml
spec:
  postgres: { ... }                          # required: the catalog's database
  trino:
    workers: 2                               # 0 runs queries on the coordinator
    postgresCredentialsSecret: trino-postgres
```

The block selects `trino`, which depends on `postgres` and, through it, on
`storage` and `cert-manager`.

Trino keeps no data of its own. Query state is ephemeral, and the durable data
stays in Postgres, so Postgres's backups and restore are Trino's recovery
story too.

**Credentials.** Before handoff, create the `data-trino` namespace and the
catalog's credential Secret in it, with the keys `username` and `password`.
For the default `app` database, copy them from CloudNativePG's
`bareplane-postgres-app` Secret, or deliver them through [SOPS](sops.md) or
[Vault](vault.md). Git holds only the Secret's name.

## Access

The coordinator listens at `http://bareplane-trino.data-trino.svc:8080`. Trino
has no authentication on plain HTTP, so Bareplane isolates the endpoint
instead. A NetworkPolicy admits only pods in namespaces labelled
`bareplane.io/trino-client: "true"`, which `data-trino` itself carries:

```sh
kubectl label namespace analytics bareplane.io/trino-client=true
```

There is no external exposure. Put an authenticating, TLS-terminating gateway
in front of Trino before you open it to people.

## What Argo owns

One Argo Application, `<cluster>-trino`, owns the `data-trino` namespace,
which uses the `restricted` Pod Security level. It contains:

- **Configuration:** the coordinator and worker configuration and the catalog
  ConfigMaps.
- **Access:** the coordinator Service and the client NetworkPolicy.
- **Workloads:** the coordinator and worker Deployments. The image is pinned
  by digest, and pods run as non-root with no capabilities.

A configuration checksum on each pod template restarts Trino when its
configuration changes.

## Verification

The `Trino query VM` CI job runs on a disposable cluster:

1. Installs cert-manager, Postgres and Trino through Argo, at the exact pull
   request revision.
2. Writes a row into the Bareplane database.
3. Checks that the worker registered with the coordinator.
4. Runs a `tpch` query.
5. Reads the row back through the `postgresql` catalog.
6. Confirms that a client in an unlabelled namespace is refused.
7. Confirms that an unchanged refresh does not restart the coordinator.
