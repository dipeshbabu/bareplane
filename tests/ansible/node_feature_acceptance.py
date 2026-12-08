"""Node Feature Discovery labelling and PCI rule checks on a disposable KVM node."""

import json
import time

from component_acceptance import ComponentAcceptance

NAMESPACE = 'node-feature-discovery'


def wait_for(predicate, message, timeout=300):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def run_node_feature_acceptance(kubectl, repository, names):
    component = ComponentAcceptance(kubectl, repository, 'node-feature-discovery')
    command, api = component.command, component.api
    component.install()
    node = names[0]

    def node_feature():
        items = api('get', 'nodefeatures.nfd.k8s-sigs.io', '-n', NAMESPACE, '-o', 'json')['items']
        return next((item for item in items if item['metadata'].get('labels', {}).get('nfd.node.kubernetes.io/node-name') == node), None)

    feature = wait_for(node_feature, 'Node Feature Discovery worker did not publish the node features')
    devices = feature['spec']['features']['instances'].get('pci.device', {}).get('elements', [])
    pci = sorted({(device['attributes'].get('vendor'), device['attributes'].get('class')) for device in devices})
    # Vendor and class IDs are public hardware identifiers of the disposable VM.
    print('Disposable VM PCI vendor/class pairs: ' + json.dumps(pci), flush=True)
    if not any(vendor == '1af4' for vendor, _ in pci):
        raise RuntimeError('PCI discovery did not report the VM virtio devices')
    if any(vendor == '10de' for vendor, _ in pci):
        raise RuntimeError('CPU-only CI node unexpectedly reports an NVIDIA device')

    def labels():
        return api('get', 'node', node, '-o', 'json')['metadata'].get('labels', {})

    wait_for(lambda: 'feature.node.kubernetes.io/kernel-version.full' in labels()
             and 'feature.node.kubernetes.io/cpu-model.vendor_id' in labels(), 'Built-in CPU and kernel labels were not applied')
    if 'bareplane.io/nvidia-gpu' in labels():
        raise RuntimeError('The NVIDIA rule labelled a node without an NVIDIA display controller')
    # Same matcher path as the GPU rule, against devices this VM really has.
    rule = dict(apiVersion='nfd.k8s-sigs.io/v1alpha1', kind='NodeFeatureRule', metadata=dict(name='ci-virtio'),
                spec=dict(rules=[dict(name='ci-virtio', labels={'bareplane.io/ci-virtio': 'true'},
                                      matchFeatures=[dict(feature='pci.device', matchExpressions=dict(vendor=dict(op='In', value=['1af4'])))])]))
    created = api('create', '-f', '-', '-o', 'json', data=rule)
    wait_for(lambda: labels().get('bareplane.io/ci-virtio') == 'true', 'A PCI NodeFeatureRule did not label the matching node')
    command('delete', '--raw=/apis/nfd.k8s-sigs.io/v1alpha1/nodefeaturerules/ci-virtio', '-f', '-',
            data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=created['metadata']['uid'])))
    wait_for(lambda: 'bareplane.io/ci-virtio' not in labels(), 'Removing the PCI rule did not remove its label')
    if 'bareplane.io/nvidia-gpu' in labels():
        raise RuntimeError('The NVIDIA rule labelled a node without an NVIDIA display controller')
    identities = {name: component.deployment_identity(name) for name in ['nfd-master', 'nfd-gc']}
    worker = api('get', 'daemonset', 'nfd-worker', '-n', NAMESPACE, '-o', 'json')['metadata']
    component.refresh()
    if {name: component.deployment_identity(name) for name in identities} != identities or \
            api('get', 'daemonset', 'nfd-worker', '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != worker['uid']:
        raise RuntimeError('Unchanged reconciliation replaced a Node Feature Discovery workload')
    print('Argo-owned Node Feature Discovery published node features and built-in labels, applied and removed a PCI rule label, '
          'left the NVIDIA rule unmatched on a CPU-only node and preserved workload identity on refresh.', flush=True)
