"""Disposable-VM acceptance for retiring and rejoining a reprovisioned worker.

The worker guest is genuinely rebuilt: its QEMU process stops, its disk is
recreated from the pinned base image and it boots with a new SSH host key.
"""
import json
import re
import subprocess
import time


def rebuild_guest(run, work, name, index, address, image, public_key, known_hosts, guests, logs, ssh, write_yaml):
    guest = guests[index]
    guest.terminate()
    try:
        guest.wait(timeout=60)
    except subprocess.TimeoutExpired:
        guest.kill()
        guest.wait(timeout=30)
    vm = work / name
    for stale in ['disk.qcow2', 'seed.img', 'host_ed25519', 'host_ed25519.pub', 'user-data', 'meta-data']:
        (vm / stale).unlink(missing_ok=True)
    host_key = vm / 'host_ed25519'
    run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', host_key])
    host_public = host_key.with_suffix('.pub').read_text().strip()
    write_yaml(vm / 'user-data', dict(
        hostname=name, manage_etc_hosts=True, disable_root=False, ssh_pwauth=False,
        users=[dict(name='root', lock_passwd=True, ssh_authorized_keys=[public_key])],
        ssh_keys=dict(ed25519_private=host_key.read_text(), ed25519_public=host_public),
    ), '#cloud-config\n')
    write_yaml(vm / 'meta-data', {'instance-id': name + '-replacement', 'local-hostname': name})
    run(['cloud-localds', '--network-config=' + str(vm / 'network-config'), vm / 'seed.img', vm / 'user-data', vm / 'meta-data'])
    run(['qemu-img', 'create', '-f', 'qcow2', '-F', 'qcow2', '-b', image, vm / 'disk.qcow2', '24G'])
    lines = [line for line in known_hosts.read_text().splitlines() if not line.startswith(address + ' ')]
    known_hosts.write_text('\n'.join(lines + [address + ' ' + host_public]) + '\n')
    log = (vm / 'console-replacement.log').open('wb')
    logs.append(log)
    guests[index] = subprocess.Popen(guest.args, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT)
    deadline = time.monotonic() + 300
    while True:
        if guests[index].poll() is not None:
            raise RuntimeError('Rebuilt worker exited before SSH readiness')
        try:
            ssh(name, 'timeout 120s cloud-init status --wait', capture_output=True, text=True)
            break
        except subprocess.CalledProcessError:
            if time.monotonic() >= deadline:
                raise RuntimeError('Rebuilt worker did not become SSH-ready') from None
            time.sleep(3)
    ssh(name, 'apt-get update -qq && apt-get install -y -qq python3-apt sudo')
    ssh(name, 'timedatectl set-ntp true')
    deadline = time.monotonic() + 120
    while ssh(name, 'timedatectl show -p NTPSynchronized --value', capture_output=True, text=True).stdout.strip() != 'yes':
        if time.monotonic() >= deadline:
            raise RuntimeError('Rebuilt worker did not synchronize its clock')
        time.sleep(2)


def run_worker_replacement_acceptance(run, repo, config_path, trust, names, hosts, apply_command, rebuild):
    kubectl = ['kubectl', '--kubeconfig', str(trust / 'admin.conf'), '--request-timeout=10s']
    worker = next(name for name in names if 'worker' in name)
    bareplane = repo / 'bin/bareplane'
    replace = [bareplane, 'bootstrap', 'replace-worker', '--approve', 'lab', '--node', worker, config_path]

    def node_names():
        return sorted(item['metadata']['name'] for item in json.loads(
            run(kubectl + ['get', 'nodes', '-o', 'json'], capture_output=True).stdout)['items'])

    def probe_nodes():
        pods = json.loads(run(kubectl + ['get', 'pods', '-l', 'app=bareplane-drain-probe', '-o', 'json'], capture_output=True).stdout)
        return [pod['spec'].get('nodeName') for pod in pods['items'] if not pod['metadata'].get('deletionTimestamp')]

    run(kubectl + ['create', 'deployment', 'bareplane-drain-probe', '--image=registry.k8s.io/pause:3.10'])
    run(kubectl + ['rollout', 'status', 'deployment/bareplane-drain-probe', '--timeout=180s'])
    if probe_nodes() != [worker]:
        raise RuntimeError('The drain probe did not start on the worker')
    before = json.loads((trust / 'progress.json').read_text())

    output = run(replace, capture_output=True, text=True).stdout
    print(output, flush=True)
    if 'retired' not in output or worker in node_names() or not (trust / 'replace-worker.json').exists():
        raise RuntimeError('The worker was not drained, removed and recorded')
    if worker in probe_nodes():
        raise RuntimeError('A workload remained on the retired worker')
    blocked = subprocess.run([str(arg) for arg in apply_command], capture_output=True, text=True, timeout=600)
    if blocked.returncode == 0 or 'being replaced' not in blocked.stderr:
        raise RuntimeError('Ordinary apply was not blocked during the replacement')

    rebuild(worker)
    early = subprocess.run([str(arg) for arg in replace], capture_output=True, text=True, timeout=600)
    if early.returncode == 0:
        raise RuntimeError('The rejoin ran before the new host key was approved')
    run([bareplane, 'bootstrap', 'trust', '--rotate', config_path], input=b'lab\n')

    output = run(replace, capture_output=True, text=True).stdout
    print(output, flush=True)
    after = json.loads((trust / 'progress.json').read_text())
    if ('rejoined' not in output or node_names() != sorted(names) or (trust / 'replace-worker.json').exists()
            or after['trustSHA256'] == before['trustSHA256'] or after['contractSHA256'] != before['contractSHA256']
            or after['completed'] != 8 or after['active']):
        raise RuntimeError('The reprovisioned worker did not rejoin with rebound trust')
    run(kubectl + ['rollout', 'status', 'deployment/bareplane-drain-probe', '--timeout=300s'])
    if probe_nodes() != [worker]:
        raise RuntimeError('Workloads did not schedule on the rejoined worker')
    repeat = run(apply_command, capture_output=True, text=True).stdout
    if re.findall(r'^PASS\s+(\S+)', repeat, re.M) != ['health']:
        raise RuntimeError('Health-only apply did not pass after the worker replacement')
    run(kubectl + ['delete', 'deployment', 'bareplane-drain-probe', '--wait=true'])
    print('Worker ' + worker + ' was drained, removed, rebuilt with a new host key, rejoined under rotated trust '
          'and passed the full health gate.', flush=True)
