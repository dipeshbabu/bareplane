#!/usr/bin/env python3
"""Curate the checksum-pinned CloudNativePG 1.30.2 and Barman Cloud Plugin 0.16.0 releases; never fetch latest."""

import base64
import hashlib
from pathlib import Path
import sys

import yaml


OPERATOR_SHA256 = 'ea4cc355b394e10661d30c6b409cefb19029dd973bccb76b1ed8c789985bc68c'
OPERATOR_COMMIT = '30cca36d32328a78dc96c51db966ce629d5b72db'
PLUGIN_SHA256 = 'aee614683892dd4b44ff9f7afaca55254f1c28de17abbaa0552bf2e1228f7155'
PLUGIN_COMMIT = 'cd3b9faeb18466bc1195688589dc20db2b247f15'
OPERATOR_IMAGE = ('ghcr.io/cloudnative-pg/cloudnative-pg:1.30.2@sha256:'
                  'f96f6be3d81ec93819b443c665c575c609342fca840df90d4d87dae314a5b913')
PLUGIN_IMAGE = ('ghcr.io/cloudnative-pg/plugin-barman-cloud:v0.16.0@sha256:'
                '6404a416718bd7aad943c67a25a7bb20d0558b43edfeab0bf167f013ca435882')
SIDECAR_IMAGE = ('ghcr.io/cloudnative-pg/plugin-barman-cloud-sidecar:v0.16.0@sha256:'
                 'c669259e20ed1e11fad821f735c396c19d929985aa05b9544b13ecc8b5a386d0')
TOLERATIONS = [{'key': 'node-role.kubernetes.io/control-plane', 'operator': 'Exists', 'effect': 'NoSchedule'}]


def annotate(obj):
    metadata = obj['metadata']
    metadata.setdefault('annotations', {}).update({'bareplane.io/cluster': 'BAREPLANE_CLUSTER_NAME', 'bareplane.io/component': 'postgres'})
    if obj['kind'] in {'Namespace', 'CustomResourceDefinition'}:
        metadata['annotations']['argocd.argoproj.io/sync-wave'] = '-30'
    else:
        metadata['annotations']['argocd.argoproj.io/sync-wave'] = '-20'


def curate_operator(data):
    if hashlib.sha256(data).hexdigest() != OPERATOR_SHA256:
        raise ValueError('Input is not the reviewed CloudNativePG 1.30.2 release')
    objects = []
    for obj in yaml.safe_load_all(data):
        if not obj:
            continue
        annotate(obj)
        if obj['kind'] == 'Deployment':
            pod = obj['spec']['template']['spec']
            pod['tolerations'] = TOLERATIONS
            for container in pod['containers']:
                if container['image'] != 'ghcr.io/cloudnative-pg/cloudnative-pg:1.30.2':
                    raise ValueError('Unexpected CloudNativePG operator image')
                container['image'] = OPERATOR_IMAGE
                for variable in container.get('env', []):
                    if variable['name'] == 'OPERATOR_IMAGE_NAME':
                        variable['value'] = OPERATOR_IMAGE
        objects.append(obj)
    return (f'# CloudNativePG 1.30.2, Apache-2.0; curated by hack/vendor_postgres.py.\n# Source commit: {OPERATOR_COMMIT}\n'
            f'# Source SHA256: {OPERATOR_SHA256}\n' + yaml.safe_dump_all(objects, sort_keys=False, width=120)).encode()


def curate_plugin(data):
    if hashlib.sha256(data).hexdigest() != PLUGIN_SHA256:
        raise ValueError('Input is not the reviewed Barman Cloud Plugin 0.16.0 release')
    objects = []
    for obj in yaml.safe_load_all(data):
        if not obj:
            continue
        annotate(obj)
        if obj['kind'] == 'Secret':
            if base64.b64decode(obj['data']['SIDECAR_IMAGE']).decode() != 'ghcr.io/cloudnative-pg/plugin-barman-cloud-sidecar:v0.16.0':
                raise ValueError('Unexpected Barman Cloud sidecar image')
            obj['data']['SIDECAR_IMAGE'] = base64.b64encode(SIDECAR_IMAGE.encode()).decode()
        if obj['kind'] == 'Deployment':
            pod = obj['spec']['template']['spec']
            pod['tolerations'] = TOLERATIONS
            for container in pod['containers']:
                if container['image'] != 'ghcr.io/cloudnative-pg/plugin-barman-cloud:v0.16.0':
                    raise ValueError('Unexpected Barman Cloud plugin image')
                container['image'] = PLUGIN_IMAGE
                container['args'] = [arg.replace('--log-level=debug', '--log-level=info') for arg in container['args']]
                container['resources'] = dict(requests=dict(cpu='50m', memory='64Mi'), limits=dict(memory='256Mi'))
        objects.append(obj)
    return (f'# Barman Cloud Plugin 0.16.0, Apache-2.0; curated by hack/vendor_postgres.py.\n# Source commit: {PLUGIN_COMMIT}\n'
            f'# Source SHA256: {PLUGIN_SHA256}\n' + yaml.safe_dump_all(objects, sort_keys=False, width=120)).encode()


if __name__ == '__main__':
    if len(sys.argv) != 3:
        raise SystemExit('usage: vendor_postgres.py /path/to/cnpg-1.30.2.yaml /path/to/plugin-barman-cloud-manifest.yaml')
    target = Path(__file__).resolve().parents[1] / 'internal/render/gitops/assets/postgres'
    target.mkdir(parents=True, exist_ok=True)
    for name, result in [('operator.yaml', curate_operator(Path(sys.argv[1]).read_bytes())),
                         ('plugin.yaml', curate_plugin(Path(sys.argv[2]).read_bytes()))]:
        (target / name).write_bytes(result)
        print(f'Vendored {name}: {len(result)} bytes; SHA256 {hashlib.sha256(result).hexdigest()}')
