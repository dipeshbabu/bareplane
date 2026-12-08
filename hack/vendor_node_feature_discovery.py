#!/usr/bin/env python3
"""Curate Node Feature Discovery v0.20.1's default overlay from a pinned source checkout; never fetch latest.

Equivalent to `kustomize build deployment/overlays/default` at the pinned
commit: namespace, generated configuration and the common JSON patches are
applied here so the vendored payload stays one reviewable flat file.
"""

import hashlib
from pathlib import Path
import sys

import yaml


SOURCE_COMMIT = '848df700cb6438122b0ede644b4ca6bf2ac4234f'
IMAGE = ('registry.k8s.io/nfd/node-feature-discovery:v0.20.1@sha256:'
         '6fc5c9af9176e1acb5ce57a4a1d0c0d3eb25cd34f5bdd0efefebf0efe45a8379')
NAMESPACE = 'node-feature-discovery'
TOLERATIONS = [{'key': 'node-role.kubernetes.io/control-plane', 'operator': 'Exists', 'effect': 'NoSchedule'}]
# SHA256 of each input with LF line endings.
SOURCES = {
    'base/rbac/master-serviceaccount.yaml': '32373ae05f89d0c0d03810b6bc9157f364acdad4a59ec1a3b3496de2471c0495',
    'base/rbac/master-clusterrole.yaml': '85e4c71ebae5a14b2923f78a1c2fe9bbed6cad5583e4f5a0f16373a1a9e6d93f',
    'base/rbac/master-clusterrolebinding.yaml': '147736c046b94862ab285307262ff08903591799201dadb22300d46eae41d89a',
    'base/rbac/worker-serviceaccount.yaml': '5cae2b81ac2de2daad9459a2984454383b2cea41f175b5471153809fa96c70f6',
    'base/rbac/worker-role.yaml': '87bb724c9de80831f7ddc848ea1c7b262c011522cd8ad357532d87f8f6171493',
    'base/rbac/worker-rolebinding.yaml': '5789ae994dc1e73f7c3b2c55cd8a62c355485754fa68bb223956d65cad8a547e',
    'base/nfd-crds/nfd-api-crds.yaml': '95e5334016af6d8b8e90958cc52917398cb2192acb556e2fc2652e4ce6065a0f',
    'base/master/master-deployment.yaml': '5e97eb29777bf90d39b2e6d4ca7ee3249ea3cb8337b6e163a25d6db7240626a7',
    'base/worker-daemonset/worker-daemonset.yaml': '0f95b4a66b2114c4b06227136db0d28981e7ef2cc5d209eb58e2c58b58225046',
    'base/gc/gc-clusterrole.yaml': '1b9271e0aa76513d3fde6030c62ad15a0e1cb4e243f26eaca319df6cea201536',
    'base/gc/gc-clusterrolebinding.yaml': '3d3696f52b8f8088bc06bfbf90663ce6178215951c9d8d624118ac59709b6549',
    'base/gc/gc-serviceaccount.yaml': 'b16f5595531d78c7a2c700218e7940b5b29ca6990daf8762575b70cd21cf6a0c',
    'base/gc/gc.yaml': 'a00e9ce5ee75dcb354fa425e9f62dcf37e5c22b979574852b6bb1a16fc2daee1',
    'overlays/default/namespace.yaml': '0885c927d6b626f25ab55433230a45b0af96fe20b4601cc90ee7091e1a7248ec',
    'components/common/env.yaml': 'd225a6384e2a77122236ca2e2d0d97a5d32ebad8cc8abbf8772f3b334ad970ed',
    'components/common/securitycontext.yaml': '976980a6103b8f16004be560a9dd482fe678dd2854a628e1aec3e5f8939a035e',
    'components/common/master-mounts.yaml': '1e780adafc3609bf539f7c45ce3b34d7e69d4fc7efc49c16e372829d838969e1',
    'components/common/worker-mounts.yaml': '63b079c0c20237bf40f0c63f5a4aa314a72106b6ce0f2300b2af3b20c710fd0a',
    'components/worker-config/nfd-worker.conf.example': '6ed85a0dc90925aa98fe4890fbf9827de97e5ae1030b12ebbb28f0f5079169c9',
    'components/master-config/nfd-master.conf.example': '3bdfc29bc33d736da08959c3efd65dd36c690070e09b8cc5164dd2b84141cf99',
}


def read(root, name):
    data = (root / name).read_bytes().replace(b'\r\n', b'\n')
    expected = SOURCES[name]
    digest = hashlib.sha256(data).hexdigest()
    if expected is not None and digest != expected:
        raise ValueError(name + ' is not the reviewed Node Feature Discovery v0.20.1 source')
    return data


def apply(obj, patches):
    for patch in patches:
        if patch['op'] != 'add':
            raise ValueError('Unexpected patch operation')
        *parents, last = patch['path'].strip('/').split('/')
        target = obj
        for key in parents:
            target = target[int(key)] if isinstance(target, list) else target[key]
        if last == '-':
            target.append(patch['value'])
        else:
            target[last] = patch['value']


def curate(root):
    def load(name):
        return [obj for obj in yaml.safe_load_all(read(root, name)) if obj]

    def patch(name):
        return yaml.safe_load(read(root, name))

    objects = []
    for name in SOURCES:
        if name.startswith(('base/', 'overlays/')):
            objects += load(name)
    configs = {'nfd-worker-conf': ('nfd-worker.conf', read(root, 'components/worker-config/nfd-worker.conf.example').decode()),
               'nfd-master-conf': ('nfd-master.conf', read(root, 'components/master-config/nfd-master.conf.example').decode())}
    for name, (key, value) in configs.items():
        objects.append({'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {'name': name}, 'data': {key: value}})
    for obj in objects:
        metadata = obj['metadata']
        if obj['kind'] not in {'Namespace', 'CustomResourceDefinition', 'ClusterRole', 'ClusterRoleBinding'}:
            metadata['namespace'] = NAMESPACE
        for subject in obj.get('subjects', []):
            if subject.get('kind') == 'ServiceAccount':
                subject['namespace'] = NAMESPACE
        metadata.setdefault('annotations', {}).update({'bareplane.io/cluster': 'BAREPLANE_CLUSTER_NAME', 'bareplane.io/component': 'node-feature-discovery',
                                                       'argocd.argoproj.io/sync-wave': '-30' if obj['kind'] in {'Namespace', 'CustomResourceDefinition'} else '-20'})
        if obj['kind'] == 'Namespace':
            # The worker reads hostPath /sys, /boot and /lib read-only.
            metadata['labels'] = {'pod-security.kubernetes.io/enforce': 'privileged'}
        if obj['kind'] in {'Deployment', 'DaemonSet'}:
            name = metadata['name']
            if metadata.get('labels', {}).get('app') != 'nfd' or name not in {'nfd-master', 'nfd-worker', 'nfd-gc'}:
                raise ValueError('Unexpected Node Feature Discovery workload')
            apply(obj, patch('components/common/env.yaml'))
            apply(obj, patch('components/common/securitycontext.yaml'))
            if name == 'nfd-master':
                apply(obj, patch('components/common/master-mounts.yaml'))
            if name == 'nfd-worker':
                apply(obj, patch('components/common/worker-mounts.yaml'))
            pod = obj['spec']['template']['spec']
            # Upstream prefers control planes for the master with an Equal
            # toleration; Bareplane schedules every workload on any node.
            pod['tolerations'] = TOLERATIONS
            for container in pod['containers']:
                if container['image'] != 'registry.k8s.io/nfd/node-feature-discovery:v0.20.1':
                    raise ValueError('Unexpected Node Feature Discovery image')
                container['image'] = IMAGE
    return (f'# Node Feature Discovery v0.20.1, Apache-2.0; curated by hack/vendor_node_feature_discovery.py.\n'
            f'# Source commit: {SOURCE_COMMIT} (deployment/overlays/default)\n'
            + yaml.safe_dump_all(objects, sort_keys=False, width=120)).encode()


if __name__ == '__main__':
    if len(sys.argv) != 2:
        raise SystemExit('usage: vendor_node_feature_discovery.py /path/to/node-feature-discovery/deployment')
    target = Path(__file__).resolve().parents[1] / 'internal/render/gitops/assets/node-feature-discovery/upstream.yaml'
    target.parent.mkdir(parents=True, exist_ok=True)
    result = curate(Path(sys.argv[1]))
    target.write_bytes(result)
    print(f'Vendored {len(result)} bytes; SHA256 {hashlib.sha256(result).hexdigest()}')
