# Cilium upgrades

Bootstrap installs Cilium as the Helm release `bareplane-cilium`. Changing
`spec.kubernetes.ciliumVersion` and re-running `bootstrap apply` is refused,
because the changed configuration no longer matches recorded bootstrap
progress. Upgrade explicitly instead:

```bash
# edit spec.kubernetes.ciliumVersion, then:
bareplane bootstrap render bareplane.yaml
bareplane bootstrap etcd-snapshot --approve homelab bareplane.yaml
bareplane bootstrap cilium-upgrade --approve homelab bareplane.yaml
```

## Which upgrades are allowed

Only reviewed versions with chart and image pins can be targets. Currently
those are 1.20.0 and 1.20.1, within the supported range `>= 1.20.0` and
`< 1.21.0`.

Bareplane proves the running version rather than trusting a flag. It
re-renders your configuration with each reviewed Cilium version in turn, and
exactly one must reproduce the recorded bootstrap fingerprint. That proves
the cluster was bootstrapped with that version and that nothing else in the
configuration changed. Topology, network, VIP, Kubernetes version, key or SSH
trust changes are refused, not adopted.

Allowed changes are patch upgrades and single-minor upgrades. Downgrades,
skipped minors and major changes are refused. If the configuration already
matches recorded progress, the command makes no changes and reports success.

## What happens

The command uses the same checks as other bootstrap maintenance: exact
approval, the operation lock, completed bootstrap, input-change detection,
toolchain and authenticated preflight. It also re-verifies primary
ownership, topology and full health before changing anything. On the
primary:

1. It checks that on-node Cilium state, the deployed release chart and the
   live Helm values match the proven previous installation exactly. Values
   never change during an upgrade.
2. It downloads the checksum-pinned target chart.
3. It runs the upstream preflight DaemonSet from the target chart to pre-pull
   images on every node, then always removes it.
4. It records upgrade intent, then runs `helm upgrade --atomic --wait`. A
   failed upgrade rolls the release back.
5. It verifies the deployed chart and that every agent container uses the
   target version image.
6. It reruns Cilium readiness, including service routing without kube-proxy.
   Only then does it record completion on the node.

A final play re-verifies topology and the full health gate. Only after all of
that does the controller rebind bootstrap progress to the new configuration.
A failed or interrupted run leaves progress bound to the previous version.
Re-running the same command resumes from the recorded intent.

CI bootstraps a real three-control-plane and worker cluster on Cilium 1.20.0.
It checks that a blind `bootstrap apply` is refused, upgrades to 1.20.1, and
verifies agents, health, the rebound progress and an idempotent rerun.
