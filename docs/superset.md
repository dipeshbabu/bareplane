# Superset

`superset` runs [Apache Superset](https://superset.apache.org/) 6.1.0 for
dashboards and SQL exploration. Its metadata lives in the Bareplane
[Postgres](postgres.md), and it queries data through [Trino](trino.md). It is
an optional data service, outside the [`data` profile](data-profile.md).

## The image

The image published as `apache/superset:6.1.0` is Superset's `lean` build. It
has no Postgres driver for its own metadata and no Trino driver. Bareplane
therefore ships a reviewed recipe, [`images/superset`](../images/superset),
instead of pointing at an image that cannot work. The recipe is the official
image, pinned by digest, plus `psycopg2-binary`, `trino` and their missing
dependencies. Every driver is pinned by version and installed with
`--require-hashes`.

To use Superset:

1. Build `images/superset` in your own pipeline.
2. Push it to a registry your cluster can pull from.
3. Pin the pushed **digest** in `spec.superset.image`. Bareplane refuses an
   image reference without a digest.

Bareplane does not publish this image itself.

## Configuration

```yaml
spec:
  postgres: { ... }   # required: metadata database
  trino: { ... }      # required: query engine
  superset:
    image: registry.example.com/platform/superset:6.1.0@sha256:<digest of your build>
    runtimeSecret: superset-runtime
```

**Before handoff:**

1. Create a database for Superset, for example
   `CREATE DATABASE superset OWNER app`.
2. Create the `data-superset` namespace.
3. Create the runtime Secret in it, with these keys:
   - `secret-key`: Flask session and encryption secret;
   - `database-uri`: SQLAlchemy URL of the metadata database, for example
     `postgresql+psycopg2://app:…@bareplane-postgres-rw.data-postgres.svc:5432/superset`;
   - `admin-username` and `admin-password`: the initial administrator.

`superset_config.py` reads every secret from the environment, so no
credential appears in Git or in the rendered payload.

**Recovery.** Dashboards, charts, users and saved queries live in Postgres and
are covered by its backups and restore. Superset's pods are stateless.

## Access

Superset listens at `http://bareplane-superset.data-superset.svc:8088`. Every
API call needs a login token, and state-changing calls also need a CSRF token.

A NetworkPolicy admits only namespaces labelled
`bareplane.io/superset-client: "true"`. The `data-superset` namespace carries
Trino's client label, so Superset can reach Trino's isolated endpoint. Register
Trino in Superset as
`trino://superset@bareplane-trino.data-trino.svc:8080/postgresql`. Put a
TLS-terminating gateway in front of Superset before you expose it to people.

## What Argo owns

One Argo Application, `<cluster>-superset`, owns the `data-superset` namespace,
which uses the `restricted` Pod Security level. It contains:

- **Configuration:** the `superset_config.py` ConfigMap.
- **`bareplane-superset-init`:** a Sync-hook Job that runs `superset db
  upgrade`, creates the administrator and runs `superset init` before the web
  server rolls out.
- **The web server:** its Deployment, Service and client NetworkPolicy. It
  runs as the image's non-root user with no capabilities.

## Verification

The `Superset over Trino VM` CI job builds `images/superset` on the runner,
imports it into the disposable cluster, and uses it by digest:

1. Installs Postgres, Trino and Superset through Argo, and writes a row into
   Postgres.
2. Checks that anonymous API access is refused.
3. Logs in, registers Trino as a database, and runs a SQL Lab query that
   returns the Postgres row through Trino.
4. Confirms that an unlabelled namespace is refused.
5. Confirms that an unchanged refresh keeps Superset's identity.
