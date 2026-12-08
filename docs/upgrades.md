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

Bareplane does not execute this sequence yet. Guarded execution, etcd
snapshots and Cilium upgrades are tracked as separate operations issues under
the lifecycle epic.
