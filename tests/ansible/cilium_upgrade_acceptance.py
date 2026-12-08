"""Disposable-VM acceptance for an explicit bootstrap-owned Cilium upgrade."""
import json
import re
import subprocess

import yaml


PREVIOUS = '1.20.0'
TARGET = '1.20.1'


def agent_images(run, kubectl):
    daemonset = json.loads(run(kubectl + ['-n', 'kube-system', 'get', 'daemonset', 'cilium', '-o', 'json'],
                               capture_output=True).stdout)
    return [container['image'] for container in daemonset['spec']['template']['spec']['containers']]


def run_cilium_upgrade_acceptance(run, repo, config_path, trust, apply_command, write_yaml):
    kubectl = ['kubectl', '--kubeconfig', str(trust / 'admin.conf'), '--request-timeout=10s']
    bareplane = repo / 'bin/bareplane'
    if not all(':v' + PREVIOUS in image for image in agent_images(run, kubectl)):
        raise RuntimeError('The disposable cluster did not start on the previous Cilium version')
    before = json.loads((trust / 'progress.json').read_text())

    config = yaml.safe_load(config_path.read_text())
    config['spec']['kubernetes']['ciliumVersion'] = TARGET
    write_yaml(config_path, config)
    run([bareplane, 'bootstrap', 'render', config_path])

    blind = subprocess.run([str(arg) for arg in apply_command], capture_output=True, text=True, timeout=600)
    if blind.returncode == 0 or 'different configuration' not in blind.stderr:
        raise RuntimeError('A blind bootstrap apply accepted a Cilium version change')

    upgrade = [bareplane, 'bootstrap', 'cilium-upgrade', '--approve', 'lab', config_path]
    output = run(upgrade, capture_output=True, text=True).stdout
    print(output, flush=True)
    if 'rebound from Cilium ' + PREVIOUS + ' to ' + TARGET not in output:
        raise RuntimeError('The upgrade did not rebind bootstrap progress')

    after = json.loads((trust / 'progress.json').read_text())
    if (after['contractSHA256'] == before['contractSHA256'] or after['trustSHA256'] != before['trustSHA256']
            or after['completed'] != 8 or after['active']):
        raise RuntimeError('Bootstrap progress was not rebound correctly after the upgrade')
    images = agent_images(run, kubectl)
    if not images or not all(re.search(':v' + re.escape(TARGET) + r'(@sha256:[a-f0-9]{64})?$', image) for image in images):
        raise RuntimeError('Cilium agents do not run the target version: ' + json.dumps(images))
    leftovers = run(kubectl + ['-n', 'kube-system', 'get', 'daemonset,deployment', '-l', 'k8s-app=cilium-pre-flight-check',
                               '-o', 'name'], capture_output=True, text=True).stdout.strip()
    if leftovers or (trust / '.operation.lock').exists():
        raise RuntimeError('The upgrade left preflight resources or its operation lock behind')

    repeat = run(apply_command, capture_output=True, text=True).stdout
    if re.findall(r'^PASS\s+(\S+)', repeat, re.M) != ['health']:
        raise RuntimeError('Health-only apply did not pass after the Cilium upgrade')
    settled = (trust / 'progress.json').read_bytes()
    again = run(upgrade, capture_output=True, text=True).stdout
    if 'SKIP' not in again or (trust / 'progress.json').read_bytes() != settled:
        raise RuntimeError('A repeated Cilium upgrade was not a no-op')
    print('Cilium upgraded ' + PREVIOUS + ' -> ' + TARGET + ' across every node with preflight, atomic Helm upgrade, '
          'health gate and progress rebinding; blind apply was refused and the rerun was a no-op.', flush=True)
