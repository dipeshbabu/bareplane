"""Disposable-VM acceptance for replacing a non-primary stacked control plane."""
import json
import re
import subprocess


def etcd_members(run, kubectl, primary):
    output = run(kubectl + ['-n', 'kube-system', 'exec', 'etcd-' + primary, '--', 'etcdctl',
                            '--endpoints=https://127.0.0.1:2379', '--cacert=/etc/kubernetes/pki/etcd/ca.crt',
                            '--cert=/etc/kubernetes/pki/etcd/healthcheck-client.crt',
                            '--key=/etc/kubernetes/pki/etcd/healthcheck-client.key', 'member', 'list', '--write-out=json'],
                 capture_output=True).stdout
    return sorted(member.get('name', '') for member in json.loads(output)['members'])


def run_control_plane_replacement_acceptance(run, repo, config_path, trust, names, apply_command, rebuild):
    kubectl = ['kubectl', '--kubeconfig', str(trust / 'admin.conf'), '--request-timeout=20s']
    controls = sorted(name for name in names if 'control' in name)
    primary, target = controls[0], controls[1]
    bareplane = repo / 'bin/bareplane'
    replace = [bareplane, 'bootstrap', 'replace-control-plane', '--approve', 'lab', '--node', target, config_path]
    if etcd_members(run, kubectl, primary) != controls:
        raise RuntimeError('The disposable cluster does not start with three stacked etcd members')

    no_snapshot = subprocess.run([str(arg) for arg in replace], capture_output=True, text=True, timeout=600)
    if no_snapshot.returncode == 0 or 'verified etcd snapshot' not in no_snapshot.stderr:
        raise RuntimeError('A control plane was retired without a recent verified etcd snapshot')
    primary_attempt = subprocess.run([str(arg) for arg in replace[:-3] + ['--node', primary, config_path]],
                                     capture_output=True, text=True, timeout=600)
    if primary_attempt.returncode == 0 or 'primary control plane' not in primary_attempt.stderr:
        raise RuntimeError('The primary control plane was accepted for replacement')

    run([bareplane, 'bootstrap', 'etcd-snapshot', '--approve', 'lab', config_path])
    before = json.loads((trust / 'progress.json').read_text())
    output = run(replace, capture_output=True, text=True).stdout
    print(output, flush=True)
    nodes = [item['metadata']['name'] for item in json.loads(run(kubectl + ['get', 'nodes', '-o', 'json'], capture_output=True).stdout)['items']]
    if 'retired' not in output or target in nodes or etcd_members(run, kubectl, primary) != [c for c in controls if c != target]:
        raise RuntimeError('The control plane and its etcd member were not removed exactly')
    run(kubectl + ['get', '--raw=/readyz'])

    rebuild(target)
    run([bareplane, 'bootstrap', 'trust', '--rotate', config_path], input=b'lab\n')
    output = run(replace, capture_output=True, text=True).stdout
    print(output, flush=True)
    after = json.loads((trust / 'progress.json').read_text())
    if ('rejoined' not in output or etcd_members(run, kubectl, primary) != controls
            or after['trustSHA256'] == before['trustSHA256'] or after['contractSHA256'] != before['contractSHA256']
            or (trust / 'replace-worker.json').exists()):
        raise RuntimeError('The rebuilt control plane did not rejoin etcd with rebound trust')
    repeat = run(apply_command, capture_output=True, text=True).stdout
    if re.findall(r'^PASS\s+(\S+)', repeat, re.M) != ['health']:
        raise RuntimeError('Health-only apply did not pass after the control-plane replacement')
    print('Control plane ' + target + ' was retired with its etcd member under quorum checks, rebuilt with a new host key, '
          'rejoined as a stacked etcd member and passed the full health gate.', flush=True)
