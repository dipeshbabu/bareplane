# Upgrade planning

Changing `spec.kubernetes.version` does not upgrade a cluster, and re-running
`bootstrap apply` is never an upgrade: the changed configuration invalidates the
recorded bootstrap progress binding and apply refuses it. Plan the change first:

```bash
bareplane upgrade plan bareplane.yaml
```

The command is read-only. It takes no lock and writes no state, generated
output, credentials or cluster objects.

## What it checks

Before contacting the cluster it requires:

- complete recorded bootstrap progress for the same cluster name, with no
  active or interrupted phase. Untracked clusters are never adopted.
- no pending bootstrap reset and no active bootstrap operation.
- the private project kubeconfig at `.bareplane/state/bootstrap/admin.conf`.
  It must be an owner-only regular file. If it was lost, recover it with
  `bootstrap recover-kubeconfig`.

It then runs exactly two read-only `kubectl` calls, `version` and `get nodes`,
pinned to that kubeconfig. They run in an isolated environment: a temporary
private `HOME` and cache, kuberc disabled, and no `KUBECONFIG` or global
`~/.kube/config`. Each call has a time limit and capped output.

The observed versions are checked against the Kubernetes/kubeadm version-skew
policy:

| Change | Result |
| --- | --- |
| Configured version equals the running version | `change: none` |
| Higher patch in the same minor | `change: patch`, with a sequence |
| Exactly the next minor | `change: minor`, with a sequence |
| Downgrade or major change | refused |
| Skipping minors | refused, listing the required intermediate minors |
| Running or target version outside Bareplane's supported range | refused |
| A kubelet differs from the API server, or a node is not Ready | refused: the cluster is skewed or unhealthy and needs explicit recovery |
| Observed control-plane/worker counts differ from configuration | refused |
| Controller kubectl more than one minor from the API server | refused |
| Pre-release, build-suffixed or malformed versions, or unreadable API responses | refused |

Refusals list every reason and exit non-zero.

## The planned sequence

A supported plan orders the upstream kubeadm procedure for the observed
nodes:

1. Take and verify an etcd snapshot with
   [`bootstrap etcd-snapshot`](etcd-backup.md) and confirm a maintenance window.
2. Install the target controller kubectl and review Cilium/kube-vip
   compatibility. Upgrade Cilium separately with
   [`bootstrap cilium-upgrade`](cilium-upgrade.md).
3. On the first control plane (sorted by name), run `kubeadm upgrade plan`
   and then `kubeadm upgrade apply`. This is the only node that runs
   `upgrade apply`.
4. Upgrade each remaining control plane one at a time with
   `kubeadm upgrade node`.
5. Upgrade each worker one at a time.
6. Verify every node at the target version and run the full health gate.

Every node is drained, its kubelet and kubectl are upgraded, kubelet is
restarted, and the node is uncordoned.

## Running the upgrade

```bash
bareplane bootstrap etcd-snapshot --approve homelab bareplane.yaml
# edit spec.kubernetes.version, install the target controller kubectl, then:
bareplane bootstrap render bareplane.yaml
bareplane bootstrap kubernetes-upgrade --approve homelab bareplane.yaml
```

`kubernetes-upgrade` first reads the live cluster with the same read-only
skew policy as `upgrade plan`. It then proves that the configuration with only
`spec.kubernetes.version` set to the running version reproduces recorded
bootstrap progress, so no other change can ride along.

It also requires:

- a verified etcd snapshot from the last 24 hours
- the bootstrap maintenance guards: approval, lock, preflight and
  input-change detection

It records the step privately, then runs the sequence above. For each node,
one at a time and primary first:

1. Verify that its init or join ownership markers belong to this cluster at
   the previous or target version.
2. Repoint the managed apt source and pins, then upgrade kubeadm and
   cri-tools.
3. Run `kubeadm upgrade plan` and `apply` on the primary, or
   `kubeadm upgrade node` on the others.
4. Drain the node, upgrade and hold kubelet and kubectl, and restart
   kubelet.
5. Wait for Ready at the target version with an unchanged node UID.
6. Uncordon it and rebind its ownership markers to the target version.
7. After every node is upgraded, a final serial pass carries
   [kubelet serving TLS](kubelet-tls.md) across on each node where it is enabled. `kubeadm upgrade` rewrites `/var/lib/kubelet/config.yaml` from the
   cluster's `kubelet-config` ConfigMap and drops the node-local
   `serverTLSBootstrap: true`. The controller strictly plans the same
   single-field change on the new bytes. The node accepts them as its new
   original only after a completed transition, refuses any other byte change,
   records the new backup, and restarts kubelet on the reviewed setting. The
   already approved serving certificate stays in use, so a later
   `bootstrap kubelet-tls` makes no new approvals.

A final play reruns topology and the full health gate. Only then is bootstrap
progress rebound and the record removed. An interrupted upgrade resumes from
the record with the same command, and nodes already at the target are only
verified and rebound. Other bootstrap commands refuse to run until it
finishes. Once complete, rerunning reports `SKIP`.

CI bootstraps a real three-control-plane and worker cluster on 1.36.3 and
upgrades it to 1.36.4. It refuses a blind apply and checks every kubelet, the
kubeadm `ClusterConfiguration`, uncordoned nodes, the health gate and an
idempotent rerun.
