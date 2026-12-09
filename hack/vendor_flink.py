#!/usr/bin/env python3
"""Render and curate the Apache Flink Kubernetes Operator 1.16.1 chart; never fetch latest.

The operator is distributed only as a Helm chart, so the reviewed payload is
`helm template` of the checksum-pinned release chart with a pinned Helm,
followed by Bareplane's curation. CI re-runs this script and fails when the
committed payload differs, so the vendored file always matches upstream.

usage: vendor_flink.py /path/to/helm /path/to/flink-kubernetes-operator-1.16.1-helm.tgz [output]
"""

import hashlib
from pathlib import Path
import subprocess
import sys

import yaml


CHART_SHA512 = ('c10d08e6246c987bc4513fb198112a52903eccec5616161e429c4f4a466c9181'
                '266c226509f591ec26e45a3ffb104febd5bb7c371c3c8132fe58cac40603d4fe')
HELM_VERSION = 'v3.22.2'
NAMESPACE = 'data-flink'
OPERATOR_DIGEST = 'sha256:ccdd39d45fc4ffa97de08075302973aa2016bc2f4c9e65ad0b764a12555a4dfe'
TOLERATIONS = [{'key': 'node-role.kubernetes.io/control-plane', 'operator': 'Exists', 'effect': 'NoSchedule'}]


def render(helm, chart):
    data = Path(chart).read_bytes()
    if hashlib.sha512(data).hexdigest() != CHART_SHA512:
        raise ValueError('Input is not the reviewed Flink Kubernetes Operator 1.16.1 chart')
    version = subprocess.run([helm, 'version', '--template', '{{.Version}}'], check=True, capture_output=True, text=True).stdout.strip()
    if version != HELM_VERSION:
        raise ValueError('Render with the pinned Helm ' + HELM_VERSION + ', not ' + version)
    return subprocess.run([
        helm, 'template', 'flink-kubernetes-operator', chart, '--namespace', NAMESPACE, '--include-crds',
        # The admission webhook would need its own cert-manager chain; CRD
        # schemas still validate every FlinkDeployment.
        '--set', 'webhook.create=false',
        '--set', 'image.digest=' + OPERATOR_DIGEST,
        '--set', 'watchNamespaces={' + NAMESPACE + '}',
        '--set', 'operatorPod.resources.requests.cpu=100m',
        '--set', 'operatorPod.resources.requests.memory=512Mi',
        '--set', 'operatorPod.resources.limits.memory=1Gi',
    ], check=True, capture_output=True, text=True).stdout


def curate(rendered):
    objects = []
    for obj in yaml.safe_load_all(rendered):
        if not obj:
            continue
        metadata = obj['metadata']
        # Helm release bookkeeping labels are not Git-owned state.
        for key in ['helm.sh/chart', 'app.kubernetes.io/managed-by']:
            metadata.get('labels', {}).pop(key, None)
        annotations = metadata.setdefault('annotations', {})
        annotations.pop('helm.sh/resource-policy', None)
        annotations.update({'bareplane.io/cluster': 'BAREPLANE_CLUSTER_NAME', 'bareplane.io/component': 'flink',
                            'argocd.argoproj.io/sync-wave': '-30' if obj['kind'] == 'CustomResourceDefinition' else '-20'})
        if obj['kind'] == 'Deployment':
            pod = obj['spec']['template']['spec']
            pod['tolerations'] = TOLERATIONS
            pod['securityContext'] = {'runAsNonRoot': True, 'runAsUser': 9999, 'runAsGroup': 9999, 'fsGroup': 9999,
                                      'seccompProfile': {'type': 'RuntimeDefault'}}
            for container in pod['containers']:
                if not container['image'].endswith('@' + OPERATOR_DIGEST):
                    raise ValueError('Operator image is not digest pinned')
                container['securityContext'] = {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}}
        objects.append(obj)
    kinds = sorted({obj['kind'] for obj in objects})
    if 'MutatingWebhookConfiguration' in kinds or 'ValidatingWebhookConfiguration' in kinds or 'Certificate' in kinds:
        raise ValueError('The webhook must stay disabled')
    return ('# Apache Flink Kubernetes Operator 1.16.1, Apache-2.0; rendered and curated by hack/vendor_flink.py\n'
            f'# with Helm {HELM_VERSION}. Chart SHA512: {CHART_SHA512}\n'
            + yaml.safe_dump_all(objects, sort_keys=False, width=120)).encode()


if __name__ == '__main__':
    if len(sys.argv) not in {3, 4}:
        raise SystemExit(__doc__)
    target = Path(sys.argv[3]) if len(sys.argv) == 4 else \
        Path(__file__).resolve().parents[1] / 'internal/render/gitops/assets/flink/operator.yaml'
    target.parent.mkdir(parents=True, exist_ok=True)
    result = curate(render(sys.argv[1], sys.argv[2]))
    target.write_bytes(result)
    print(f'Vendored {len(result)} bytes; SHA256 {hashlib.sha256(result).hexdigest()}')
