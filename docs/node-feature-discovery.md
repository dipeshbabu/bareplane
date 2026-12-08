# Node Feature Discovery

`node-feature-discovery` installs the reviewed
[Node Feature Discovery](https://kubernetes-sigs.github.io/node-feature-discovery/)
v0.20.1. It labels each node with the hardware and kernel features it reports.
It is the first part of the AI path, and the only one that needs no GPU
hardware.

Enable it explicitly:

```yaml
spec:
  components:
    enabled: [node-feature-discovery]
```

It depends only on Argo CD and installs no drivers, device plugins or host
agents beyond its own read-only worker. CPU-only clusters gain CPU and kernel
labels and nothing NVIDIA-specific. The `ai` profile stays unavailable until
GPU passthrough, drivers, scheduling and a model workload are verified end to
end on real hardware (see #75).

## What Argo owns

One Argo Application, `<cluster>-node-feature-discovery`, owns the
`node-feature-discovery` namespace and the following:

- **NFD components:** the NFD CRDs, RBAC, the master and garbage-collector
  Deployments, and the worker DaemonSet. The image is pinned by digest.
  `hack/vendor_node_feature_discovery.py` builds the manifests from the
  upstream `deployment/overlays/default` at the pinned commit, after checking
  each source file's SHA256.
- **Namespace security:** the namespace uses the `privileged` Pod Security
  level, because the worker mounts `/sys`, `/boot` and the host libraries
  read-only to inspect hardware. Containers still drop every capability and
  run as non-root with read-only root filesystems.
- **The `bareplane-nvidia-gpu` NodeFeatureRule:** it labels a node
  `bareplane.io/nvidia-gpu=true` only when NFD reports a PCI device from
  vendor `10de` (NVIDIA) with class `0300` (VGA) or `0302` (3D controller).
  Later GPU scheduling will select nodes by this label.

All workloads tolerate control-plane taints, so single-node clusters are
covered too. The NFD master owns node labels and the workers own `NodeFeature`
objects. Argo does not track either, so labels follow the hardware rather than
Git.

## Verification

The `Node feature discovery VM` CI job runs on a disposable VM:

1. Installs the component through Argo, at the exact pull request revision.
2. Waits until the worker publishes the node's `NodeFeature` with its PCI
   devices, and the master applies built-in CPU and kernel labels.
3. Adds a temporary rule that matches the VM's virtio PCI devices (vendor
   `1af4`), using the same matching path as the GPU rule. Checks that the
   label appears, then removes the rule and checks that the label goes away.
4. Confirms that this CPU-only node reports no NVIDIA device and never gets
   `bareplane.io/nvidia-gpu`.
5. Confirms that an unchanged refresh keeps every NFD workload's identity.

A real NVIDIA GPU has not yet been seen through this rule. That proof needs
Proxmox PCI passthrough hardware and remains part of #75.
