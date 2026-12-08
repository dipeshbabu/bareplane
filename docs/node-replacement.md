# Replacing a worker

Use this when a worker machine failed or must be rebuilt. The replacement must
keep the same configured name and SSH address: topology, network or address
changes are configuration changes and are not adopted. Control planes are
refused here because they carry etcd members; see the separate control-plane
workflow.

## 1. Retire the worker

```bash
bareplane bootstrap render bareplane.yaml
bareplane bootstrap replace-worker --approve homelab --node homelab-workers-2 bareplane.yaml
```

This runs only against a completed, matching bootstrap and uses the usual
maintenance guards: exact approval, the operation lock, input-change
detection, toolchain and authenticated preflight. The failed machine does not
need to be reachable. On the primary it:

1. Refuses if any PersistentVolume is pinned to the worker by
   `kubernetes.io/hostname` node affinity. Migrate or back up that data first.
2. Cordons and drains the worker, honoring PodDisruptionBudgets and skipping
   DaemonSets. Pods stuck on an unreachable node are released after 60
   seconds.
3. Deletes the Node object.
4. Verifies that exactly the other desired machines remain and are Ready.

The controller then records `replace-worker.json` in private bootstrap state.
The record holds the exact recorded progress and the public SSH trust that
existed before the rebuild. Serving-TLS receipts for the old machine move into
`recovery/replace-worker-<node>/`. While the record exists, every other
bootstrap command refuses to run.

## 2. Reprovision and trust the new machine

Rebuild the machine from a clean image with the same name and address, using
Terraform or your own tooling. Then verify and approve its new host key out of
band:

```bash
bareplane bootstrap trust --rotate bareplane.yaml
```

## 3. Rejoin

```bash
bareplane bootstrap replace-worker --approve homelab --node homelab-workers-2 bareplane.yaml
```

Bareplane first proves that every changed SSH trust entry belongs to the
replaced worker's address. Rotating any other machine's key at the same time
is refused. It then runs only:

1. `host_prepare` limited to the worker
2. `kubernetes_install` limited to the worker
3. `join` limited to the primary and the worker. kubeadm receives a fresh
   short-lived token, and the join role refuses foreign or stale node-local
   state.
4. The full health gate for the whole cluster.

Only after all of that succeeds does Bareplane rebind bootstrap progress to the
rotated trust and remove the replacement record. A failed or interrupted
rejoin keeps both, so rerun the same command. If kubelet serving TLS was
enabled, run `bareplane bootstrap kubelet-tls` again afterward to enroll the
new machine.

CI rebuilds a real worker VM from a fresh disk with a new host key. It checks
that workloads leave on retirement and that ordinary apply is blocked
meanwhile. It also checks that the rejoin is refused until the new key is
approved, and that the worker rejoins and runs workloads again before the
health-only rerun passes.
