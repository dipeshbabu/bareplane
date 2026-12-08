# Upgrading and rolling back GitOps components

After [handoff](gitops-handoff.md), Argo CD and platform components follow
your repository. Bareplane never commits, pushes, opens pull requests or
triggers a sync. Every upgrade and rollback is a reviewed commit you make.

Component versions are pinned by the Bareplane release that renders them
(see [compatibility](compatibility.json)). To upgrade, install a newer
Bareplane release, check the change, then publish it.

## 1. Plan

```bash
bareplane gitops plan bareplane.yaml
```

`gitops plan` is offline and read-only:

1. It renders the current configuration in memory.
2. It compares that render with the previous intact `gitops/` export. An
   edited, extra, missing or redirected export is refused, as `gitops render`
   would refuse it.
3. It reports, per component, the added, changed and removed files and every
   container image whose version changes.

Components whose CustomResourceDefinitions change are listed first and
marked. Review and sync them before dependent components. Remaining components
follow their dependency waves.

These changes are refused for components that ship CRDs (Argo CD,
cert-manager, Vault/External Secrets):

- skipping a minor version, or changing the major version (upgrade one minor
  at a time)
- rolling back across a minor version, because Kubernetes does not downgrade
  CRDs or stored objects
- image tags that are not comparable release versions

A same-minor patch rollback is allowed. For other components, a rollback or
removal is reported as a warning to review. Bareplane disables cascading
prune, so a removed component's live resources must be deleted explicitly
after review.

## 2. Publish

```bash
bareplane gitops render bareplane.yaml
```

Copy the export into a branch of a separate checkout of your repository.
Review the Git diff, merge it, and keep the merge commit or tag as the pinned
revision. Argo applies Applications in wave order with server-side apply.
Check health in Argo and with `bareplane upgrade plan` / `bootstrap apply`
health reruns.

## Rolling back

Revert the publishing commit in your repository. Before you publish the
revert, render the previous state with the earlier Bareplane release and run
`gitops plan` against the current export. A rollback across a CRD-bearing
minor version is refused. For those, restore from backups instead:
[etcd snapshots](etcd-backup.md) and the component's own data backups.

Argo CD manages itself from the same repository, so a broken Argo CD upgrade
cannot repair itself. Keep the previous revision available. Recover with a
reviewed revert first, and use `gitops install` only on a fresh cluster.
