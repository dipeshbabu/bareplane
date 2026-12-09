# Spark

`spark` prepares a shared namespace for native
[Apache Spark on Kubernetes](https://spark.apache.org/docs/latest/running-on-kubernetes.html)
4.3.0. Applications are submitted with `spark-submit` in cluster mode. The
driver runs as a pod and creates its executor pods, which it removes when the
application ends. No third-party operator or admission webhook is installed.

## Configuration

```yaml
spec:
  spark:
    quota:
      cpu: 16          # total CPU requests for every Spark pod
      memoryGiB: 64    # total memory requests and limits
```

The block selects `spark`. It depends only on Argo CD.

**Recovery.** Spark holds no durable state of its own. Applications read from
and write to durable systems such as [Postgres](postgres.md),
[Kafka](kafka.md) or object storage. A failed application is re-submitted.
Streaming applications must keep their checkpoints on durable storage that
they configure themselves.

## What Argo owns

One Argo Application, `<cluster>-spark`, owns the `data-spark` namespace,
which uses the `restricted` Pod Security level. It contains:

- **`bareplane-spark-defaults`:** a ConfigMap with `spark-defaults.conf` and
  driver and executor pod templates. The defaults set:
  - the in-cluster master and cluster deploy mode;
  - the digest-pinned `apache/spark` image;
  - the namespace and driver service account;
  - the pod templates, which make every application pod non-root, drop every
    capability and use the `RuntimeDefault` seccomp profile.

  Executors get no API token.
- **Two service accounts:** `spark-submit` for submitters and `spark-driver`
  for drivers. Both are bound to one namespace Role that can manage pods,
  services, config maps, claims and the per-application NetworkPolicies Spark
  creates. They have no cluster-wide rights and no
  Secret access.
- **A ResourceQuota:** it caps the CPU and memory of every Spark pod together.
- **A LimitRange:** it gives helper containers default requests, so they still
  fit under the quota.

## Submitting applications

[`examples/spark-pi-job.yaml`](../examples/spark-pi-job.yaml) is a complete
submitter. It is a Kubernetes Job that runs as `spark-submit`, mounts the
defaults, and submits the bundled SparkPi example:

```sh
kubectl apply -f examples/spark-pi-job.yaml
kubectl -n data-spark logs -l spark-role=driver --tail=20
```

Copy it for your own applications. Add an application jar or Python file
baked into an image derived from the pinned one, or reference it with
`local://`. Keep each application's requests within the quota.

## Verification

The `Spark submission VM` CI job runs on a disposable cluster:

1. Installs the namespace through Argo, at the exact pull request revision.
2. Applies `examples/spark-pi-job.yaml` unchanged.
3. Checks that:
   - the driver ran as `spark-driver` under the restricted template;
   - an executor pod ran;
   - the driver reported a Pi estimate;
   - the executor was removed after completion;
   - the quota accounted for the application.
