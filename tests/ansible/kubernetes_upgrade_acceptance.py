"""Disposable-VM acceptance for a rolling kubeadm patch upgrade."""
import hashlib
import json
import os
import re
import subprocess

import yaml


PREVIOUS = '1.36.3'
TARGET = '1.36.4'
PREVIOUS_KUBECTL_SHA256 = 'ebbd080e7c2e275093b55915722043257eb24004363e20acb3c4d71919f88336'


def install_previous_kubectl(run, work):
    """Put a checksum-pinned controller kubectl for the previous version first on PATH."""
    directory = work / 'kubectl-previous'
    directory.mkdir()
    binary = directory / 'kubectl'
    run(['curl', '-fsSL', '--retry', '3', '--max-time', '300',
         'https://dl.k8s.io/release/v' + PREVIOUS + '/bin/linux/amd64/kubectl', '-o', binary])
    if hashlib.sha256(binary.read_bytes()).hexdigest() != PREVIOUS_KUBECTL_SHA256:
        raise RuntimeError('Previous kubectl checksum mismatch')
    binary.chmod(0o755)
    os.environ['PATH'] = str(directory) + os.pathsep + os.environ['PATH']
    return directory


def run_kubernetes_upgrade_acceptance(run, repo, config_path, trust, names, apply_command, write_yaml, previous_kubectl, ssh):
    bareplane = repo / 'bin/bareplane'
    kubectl = ['kubectl', '--kubeconfig', str(trust / 'admin.conf'), '--request-timeout=20s']

    def kubelet_versions():
        items = json.loads(run(kubectl + ['get', 'nodes', '-o', 'json'], capture_output=True).stdout)['items']
        return {item['metadata']['name']: item['status']['nodeInfo']['kubeletVersion'] for item in items}

    if set(kubelet_versions().values()) != {'v' + PREVIOUS}:
        raise RuntimeError('The disposable cluster did not start on the previous Kubernetes version')
    # Enable kubelet serving TLS first: kubeadm upgrade rewrites the kubelet
    # configuration, so the upgrade must carry the reviewed setting across.
    tls = [bareplane, 'bootstrap', 'kubelet-tls', '--approve', 'lab', config_path]
    run(tls)
    receipts = {path.name: path.read_bytes() for path in trust.glob('kubelet-tls-*.json')}
    if len(receipts) != len(names):
        raise RuntimeError('Serving TLS did not record every node before the upgrade')
    run([bareplane, 'bootstrap', 'etcd-snapshot', '--approve', 'lab', config_path])
    before = json.loads((trust / 'progress.json').read_text())

    config = yaml.safe_load(config_path.read_text())
    config['spec']['kubernetes']['version'] = TARGET
    write_yaml(config_path, config)
    run([bareplane, 'bootstrap', 'render', config_path])
    # Switch the controller to the target kubectl, as an operator would.
    os.environ['PATH'] = os.pathsep.join(p for p in os.environ['PATH'].split(os.pathsep) if p != str(previous_kubectl))

    plan = run([bareplane, 'upgrade', 'plan', config_path], capture_output=True, text=True).stdout
    print(plan, flush=True)
    if 'change: patch' not in plan:
        raise RuntimeError('upgrade plan did not report the patch upgrade')
    blind = subprocess.run([str(arg) for arg in apply_command], capture_output=True, text=True, timeout=600)
    if blind.returncode == 0 or 'different configuration' not in blind.stderr:
        raise RuntimeError('A blind bootstrap apply accepted a Kubernetes version change')

    upgrade = [bareplane, 'bootstrap', 'kubernetes-upgrade', '--approve', 'lab', config_path]
    output = run(upgrade, capture_output=True, text=True).stdout
    print(output, flush=True)
    after = json.loads((trust / 'progress.json').read_text())
    versions = kubelet_versions()
    if ('rebound from Kubernetes ' + PREVIOUS + ' to ' + TARGET not in output or set(versions.values()) != {'v' + TARGET}
            or sorted(versions) != sorted(names) or after['contractSHA256'] == before['contractSHA256']
            or after['trustSHA256'] != before['trustSHA256'] or (trust / 'kubernetes-upgrade.json').exists()):
        raise RuntimeError('The rolling upgrade did not finish at the target with rebound progress: ' + json.dumps(versions))
    cluster_config = json.loads(run(kubectl + ['-n', 'kube-system', 'get', 'configmap', 'kubeadm-config', '-o', 'json'],
                                    capture_output=True).stdout)['data']['ClusterConfiguration']
    if 'kubernetesVersion: v' + TARGET not in cluster_config:
        raise RuntimeError('kubeadm ClusterConfiguration was not upgraded')
    for name in names:
        unschedulable = json.loads(run(kubectl + ['get', 'node', name, '-o', 'json'], capture_output=True).stdout)['spec'].get('unschedulable')
        if unschedulable:
            raise RuntimeError('A node remained cordoned after the upgrade: ' + name)

    evidence = {}
    for name in names:
        # Only non-secret flag lines, digests, timestamps and record stage.
        script = r"""set -e
cfg=/var/lib/kubelet/config.yaml
rec=/var/lib/bareplane/bootstrap/kubelet-tls.json
echo "flags=$(grep -n serverTLSBootstrap $cfg | tr '
' ';')"
echo "config_sha=$(sha256sum $cfg | cut -c1-16) mtime=$(stat -c %y $cfg)"
echo "backup_sha=$(sha256sum /var/lib/bareplane/bootstrap/kubelet-config-before-tls.yaml | cut -c1-16)"
python3 -c 'import json;s=json.load(open("'$rec'"))["state"];print("record", s["stage"], s["originalSHA256"][:16], s["targetSHA256"][:16])'
echo "kubelet_started=$(systemctl show kubelet -p ActiveEnterTimestamp --value) now=$(date)"
"""
        evidence[name] = ssh(name, 'sh -s', input=script, capture_output=True, text=True).stdout.strip()
    print(json.dumps(evidence, indent=2), flush=True)
    for name in names:
        if 'serverTLSBootstrap: true' not in evidence[name] or 'record complete' not in evidence[name]:
            raise RuntimeError('Serving TLS was not carried across the upgrade on ' + name + ': ' + evidence[name])
    pids = {name: ssh(name, 'systemctl show kubelet --property=MainPID --value', capture_output=True, text=True).stdout.strip() for name in names}
    run(tls)
    if {path.name: path.read_bytes() for path in trust.glob('kubelet-tls-*.json')} != receipts:
        raise RuntimeError('Serving TLS needed new approvals after the upgrade')
    for name in names:
        if ssh(name, 'systemctl show kubelet --property=MainPID --value', capture_output=True, text=True).stdout.strip() != pids[name]:
            raise RuntimeError('A post-upgrade serving-TLS rerun restarted a kubelet')

    repeat = run(apply_command, capture_output=True, text=True).stdout
    if re.findall(r'^PASS\s+(\S+)', repeat, re.M) != ['health']:
        raise RuntimeError('Health-only apply did not pass after the Kubernetes upgrade')
    again = run(upgrade, capture_output=True, text=True).stdout
    if 'SKIP' not in again:
        raise RuntimeError('A repeated Kubernetes upgrade was not a no-op')
    print('Rolling kubeadm upgrade ' + PREVIOUS + ' -> ' + TARGET + ' completed on every node, primary first, with '
          'ownership markers rebound, kubelet serving TLS carried across without new approvals, health verified and an idempotent rerun.', flush=True)
