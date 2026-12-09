#!/usr/bin/env python3
"""Curate the checksum-pinned Strimzi 1.3.1 cluster operator release; never fetch latest."""

import hashlib
from pathlib import Path
import sys

import yaml


SOURCE_SHA256 = '557c1452cbf58f80714858b25203cb644de5b15edb1e9adf6bf7fcf8b22a1931'
SOURCE_COMMIT = '555c3e0f07c203911bc3cb7d13ac085bfaa81b50'
NAMESPACE = 'data-kafka'
KAFKA_VERSION = '4.3.2'
IMAGES = {
    'quay.io/strimzi/operator:1.3.1': 'sha256:55460ee268f7c7108badb50421fcb215cadd2182406c288c4a939744107a7926',
    'quay.io/strimzi/kafka:1.3.1-kafka-4.2.0': 'sha256:72bd7c7a4d87f8288bac897490e070cee33dd9aa60aa1d13eadb4a4d9871c26a',
    'quay.io/strimzi/kafka:1.3.1-kafka-4.2.1': 'sha256:713fa9968859d56bfdd4713bce1186c72886f67096d19992cd198d48463c8e95',
    'quay.io/strimzi/kafka:1.3.1-kafka-4.2.2': 'sha256:1f5da0837cb43ab52f1d50677e2368327e93851bd5f52e5130de69b96d1298fd',
    'quay.io/strimzi/kafka:1.3.1-kafka-4.3.0': 'sha256:345aea4878800c392725eb1949a462dab82175f08ddd729d61c9df472eb78e08',
    'quay.io/strimzi/kafka:1.3.1-kafka-4.3.1': 'sha256:a15f05b54941937d3bc6881985679d9f429f7af2025bcbcc045c069cf9a48905',
    'quay.io/strimzi/kafka:1.3.1-kafka-4.3.2': 'sha256:bc23e15a057a5e26e19b10eaa5be4d727b2483a1fe63f9645dcbeca4116d1013',
    'quay.io/strimzi/kafka-bridge:1.2.1': 'sha256:7146ba9b984ce6117646b666c85e96269e98ae4a13727aac3c7fb97d2f08b7b4',
    'quay.io/strimzi/buildah:1.3.1': 'sha256:7a2f75ee2a66b5cd83ebadf9be5efdf452e31cf006714e8f46f8ce16b3806b98',
    'quay.io/strimzi/maven-builder:1.3.1': 'sha256:709aa7ddfe55c355b2ad663a04c72316577b907621bc4365b39732c9f3e6a65f',
}
TOLERATIONS = [{'key': 'node-role.kubernetes.io/control-plane', 'operator': 'Exists', 'effect': 'NoSchedule'}]
# The operator refuses to start unless every version it supports maps to an
# image, so every mapping is kept and pinned; Bareplane renders only 4.3.2.
VERSIONED = {'STRIMZI_KAFKA_IMAGES', 'STRIMZI_KAFKA_CONNECT_IMAGES', 'STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES'}


def pinned(reference):
    if reference not in IMAGES:
        raise ValueError('Unreviewed Strimzi image: ' + reference)
    return reference + '@' + IMAGES[reference]


def curate(data):
    if hashlib.sha256(data).hexdigest() != SOURCE_SHA256:
        raise ValueError('Input is not the reviewed Strimzi 1.3.1 release')
    objects = [{'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': NAMESPACE,
                'labels': {'pod-security.kubernetes.io/enforce': 'restricted'}}}]
    for obj in yaml.safe_load_all(data):
        if not obj:
            continue
        metadata = obj['metadata']
        if obj['kind'] not in {'CustomResourceDefinition', 'ClusterRole', 'ClusterRoleBinding'}:
            metadata['namespace'] = NAMESPACE
        for subject in obj.get('subjects', []):
            if subject.get('namespace') != 'myproject':
                raise ValueError('Unexpected Strimzi RBAC subject')
            subject['namespace'] = NAMESPACE
        if obj['kind'] == 'Deployment':
            pod = obj['spec']['template']['spec']
            pod['tolerations'] = TOLERATIONS
            for container in pod['containers']:
                container['image'] = pinned(container['image'])
                # Operands must satisfy the namespace's restricted Pod Security level.
                container['env'].append({'name': 'STRIMZI_POD_SECURITY_PROVIDER_CLASS', 'value': 'restricted'})
                for variable in container.get('env', []):
                    value = variable.get('value', '')
                    if variable['name'] in VERSIONED:
                        mappings = [line.strip().split('=', 1) for line in value.splitlines() if line.strip()]
                        variable['value'] = ''.join(version + '=' + pinned(image) + '\n' for version, image in mappings)
                    elif value.startswith('quay.io/'):
                        variable['value'] = pinned(value)
        objects.append(obj)
    for obj in objects:
        obj['metadata'].setdefault('annotations', {}).update({'bareplane.io/cluster': 'BAREPLANE_CLUSTER_NAME', 'bareplane.io/component': 'kafka',
            'argocd.argoproj.io/sync-wave': '-30' if obj['kind'] in {'Namespace', 'CustomResourceDefinition'} else '-20'})
    text = yaml.safe_dump_all(objects, sort_keys=False, width=120)
    if 'quay.io/strimzi/' in text.replace('@sha256:', '') and any(
            line.strip().endswith(tag) for line in text.splitlines() for tag in IMAGES):
        raise ValueError('An unpinned Strimzi image remains')
    return (f'# Strimzi 1.3.1, Apache-2.0; curated by hack/vendor_kafka.py.\n# Source commit: {SOURCE_COMMIT}\n'
            f'# Source SHA256: {SOURCE_SHA256}\n' + text).encode()


if __name__ == '__main__':
    if len(sys.argv) != 2:
        raise SystemExit('usage: vendor_kafka.py /path/to/strimzi-cluster-operator-1.3.1.yaml')
    target = Path(__file__).resolve().parents[1] / 'internal/render/gitops/assets/kafka/operator.yaml'
    target.parent.mkdir(parents=True, exist_ok=True)
    result = curate(Path(sys.argv[1]).read_bytes())
    target.write_bytes(result)
    print(f'Vendored {len(result)} bytes; SHA256 {hashlib.sha256(result).hexdigest()}')
