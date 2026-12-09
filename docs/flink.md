# Flink

`flink` installs the reviewed
[Apache Flink Kubernetes Operator](https://nightlies.apache.org/flink/flink-kubernetes-operator-docs-stable/)
1.16.1. It runs stream-processing jobs, such as the Flink 2.2.1 runtime, as
`FlinkDeployment` resources in the `data-flink` namespace. Every job keeps its
checkpoints and savepoints in an off-host, S3-compatible bucket. It is an
optional data service, outside the [`data` profile](data-profile.md).

## Configuration

```yaml
spec:
  flink:
    checkpoints:
      endpointURL: https://s3.example.com
      bucket: lab-flink-state
      credentialsSecret: flink-checkpoints-s3   # ACCESS_KEY_ID, ACCESS_SECRET_KEY
      caSecret:                                 # optional, for a private CA
        name: flink-checkpoints-ca
        key: ca.crt
```

The block selects `flink`. Before handoff, create the `data-flink` namespace
and its Secrets. Git holds only their names.

## How the operator is vendored

The operator is published only as a Helm chart.
[`hack/vendor_flink.py`](../hack/vendor_flink.py) renders the release chart,
checked against its Apache SHA512, with a pinned Helm (v3.22.2), and then
applies Bareplane's curation:

- the admission webhook is disabled;
- the operator image is pinned by digest;
- the operator watches only `data-flink`, so its RBAC is namespace-scoped;
- pods run non-root with no capabilities under the `restricted` Pod Security
  level, and tolerate control-plane taints.

The CI `Quality` job re-renders the chart on every change and fails if the
committed payload differs, so the vendored file always matches upstream.

## Checkpoints, savepoints and recovery

Bareplane appends cluster defaults to the operator's configuration, and the
operator applies them to every job:

- `state.checkpoints.dir` and `state.savepoints.dir` under
  `s3://<bucket>/<cluster>/flink/`;
- the S3 endpoint, with path-style access;
- checkpoints retained when a job is cancelled;
- `NATIVE` savepoints. Flink 2 state, such as the bundled example's, cannot
  always be written in the canonical format yet, while native savepoints work
  with every state backend and restore the same way.

[`examples/flink-checkpointed-job.yaml`](../examples/flink-checkpointed-job.yaml)
is a complete job. It adds what must stay per job:

- the S3 credentials, as environment variables from the Secret;
- the bundled `flink-s3-fs-hadoop` plugin;
- a JVM truststore built from the private CA by an init container;
- checkpoints every 10 seconds, exactly once.

With `upgradeMode: savepoint`, suspending a job takes a final savepoint, and
resuming starts a new JobManager from it. Request savepoints on demand with a
`FlinkStateSnapshot`. Because job state lives in the bucket, losing the
JobManager or a node does not lose progress.

The bundled image has no Kafka connector. To consume from the Bareplane
[Kafka](kafka.md), build an image from the pinned one that adds the connector
jar.

## Verification

The `Flink savepoint VM` CI job runs on a disposable cluster:

1. Installs the operator through Argo.
2. Applies the documented job unchanged.
3. Waits until a completed checkpoint is in a private-CA TLS object store.
4. Requests a savepoint and checks that it lands in the bucket.
5. Suspends the job, which stops it onto a final savepoint in the bucket.
6. Resumes the job and checks that it runs as a new job on a new JobManager
   that logged restoring from exactly that savepoint.
7. Confirms that an unchanged refresh keeps the operator's identity.
