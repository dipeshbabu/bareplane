# Airflow

`airflow` runs the reviewed [Apache Airflow](https://airflow.apache.org/)
3.4.0. It deploys four components: the API server (which also serves the
execution API that tasks call), the scheduler, the DAG processor and the
triggerer. Tasks run on the scheduler with the `LocalExecutor`. Airflow's
metadata database is the Bareplane [PostgreSQL](postgres.md) cluster.

## Configuration

```yaml
spec:
  postgres: { ... }               # required: the metadata database
  airflow:
    runtimeSecret: airflow-runtime
```

The block selects `airflow`, which depends on `postgres`.

**Recovery.** Run history, connections and variables live in Postgres, so
Postgres's continuous archiving and tested restore cover Airflow. Airflow
pods are stateless: a replaced scheduler resumes from the database.

**Before handoff:**

1. Create a database for Airflow, for example
   `CREATE DATABASE airflow OWNER app`, or use a CloudNativePG `Database`
   resource.
2. Create the `data-airflow` namespace.
3. Create the runtime Secret in it. Git references only its name and keys:

   | Key | Value |
   |---|---|
   | `connection` | SQLAlchemy URL, for example `postgresql+psycopg2://app:…@bareplane-postgres-rw.data-postgres.svc:5432/airflow` |
   | `fernet-key` | Fernet key encrypting connections and variables |
   | `jwt-secret` | Shared secret signing API and execution tokens |
   | `api-secret-key` | Session secret for the API server |
   | `admin-username`, `admin-password` | Initial administrator |

   Deliver it by hand or through [SOPS](sops.md) or [Vault](vault.md).
   Rotating `fernet-key` requires Airflow's key-rotation procedure.

**DAGs.** Put DAG files in a ConfigMap named `airflow-dags` in `data-airflow`.
You manage this ConfigMap yourself, and Bareplane never overwrites it. Each
key becomes a file in the DAGs folder, and the DAG processor picks up changes.
For larger projects, build an image from the pinned one with your DAGs baked
in.

## Access and authentication

The API and UI listen at `http://bareplane-airflow-api.data-airflow.svc:8080`.
They use the FAB auth manager, so every API call needs a token from
`POST /auth/token` with a user's credentials.

A NetworkPolicy admits only pods in namespaces labelled
`bareplane.io/airflow-client: "true"`; `data-airflow` itself carries the
label. There is no external exposure. Put a TLS-terminating gateway in front
of Airflow before you open it to people.

## What Argo owns

One Argo Application, `<cluster>-airflow`, owns the `data-airflow` namespace,
which uses the `restricted` Pod Security level. It contains:

- **`bareplane-airflow-migrate`:** a Sync-hook Job. On every reconciliation,
  before the workloads, it runs `airflow db migrate` and `airflow fab-db
  migrate`, and creates the administrator if it is missing. Both migrations
  are idempotent.
- **The four Deployments:** they use the digest-pinned image and the
  `Recreate` strategy, run as the image's non-root user with no capabilities,
  and do not load the example DAGs.
- **The API Service and client NetworkPolicy.**

## Verification

The `Airflow workflow VM` CI job runs on a disposable cluster:

1. Installs cert-manager, Postgres and Airflow through Argo. The sync hook
   migrates the metadata database.
2. Checks that a TaskFlow DAG from `airflow-dags` is parsed and its run
   succeeds.
3. Checks that the API refuses anonymous requests and serves the run history
   with a token.
4. Deletes the scheduler, then checks that the history survives and a new
   run succeeds.
5. Confirms that a client in an unlabelled namespace is refused.
6. Confirms that an unchanged refresh keeps the API server's identity.
