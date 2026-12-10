#!/usr/bin/env python3
"""Bounded disposable Proxmox VE lab for Bareplane's guarded provider workflow.

Runs only on a disposable GitHub runner. It boots a checksum-verified Debian 13
guest with nested KVM and loopback-only forwarding, installs Proxmox VE 9 from
the checksum-verified no-subscription repository, and then drives Bareplane's
real workflow against the real Proxmox API:

  doctor/discovery -> render -> terraform plan -> apply (attested plan)
  -> rerun plan shows no changes -> replaying the consumed plan is refused

An unrelated guest created beforehand must be byte-identical afterwards. The
results are sanitized: only public versions, guest IDs and digests are printed.
"""

import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time

import yaml

REPO = Path(__file__).resolve().parents[2]
IMAGE_URL = 'https://cloud.debian.org/images/cloud/trixie/20261208-2686/debian-13-genericcloud-amd64-20261208-2686.qcow2'
IMAGE_SHA512 = ('8414e44f0a07f15e304020fdeae453fd4bccd68c4956172c77692fc4fb6431245414283335fab49c2d8ab4fd1ccec62324910a0bb743496b7eb3d5277e35e8dd')
KEYRING_URL = 'https://enterprise.proxmox.com/debian/proxmox-archive-keyring-trixie.gpg'
KEYRING_SHA256 = '136673be77aba35dcce385b28737689ad64fd785a797e57897589aed08db6e45'
HOST = 'pve-lab'
DOMAIN = 'lab.test'
API_PORT = 18006
SSH_PORT = 12222
GUEST_ADDRESS = '10.0.2.15'
CLUSTER = 'pvelab'


def run(args, **kwargs):
    kwargs.setdefault('check', True)
    return subprocess.run([str(arg) for arg in args], timeout=kwargs.pop('timeout', 2400), **kwargs)


def download(url, target, algorithm, expected):
    run(['curl', '-fsSL', '--retry', '3', url, '-o', target])
    digest = hashlib.new(algorithm, target.read_bytes()).hexdigest()
    if digest != expected:
        raise RuntimeError('Checksum mismatch for ' + url)


def wait_port(port, timeout=900):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(('127.0.0.1', port), timeout=5):
                return
        except OSError:
            time.sleep(5)
    raise RuntimeError('Port did not open: ' + str(port))


def main():
    if os.environ.get('GITHUB_ACTIONS') != 'true' or os.environ.get('BAREPLANE_DISPOSABLE_VM') != '1':
        raise SystemExit('The Proxmox lab runs only on a disposable GitHub runner')
    if not Path('/dev/kvm').exists():
        raise SystemExit('The Proxmox lab needs nested KVM on the runner')
    # As in the join-topology harness: grant the disposable runner user KVM.
    run(['sudo', 'chmod', 'a+rw', '/dev/kvm'])
    work = Path(tempfile.mkdtemp(prefix='bareplane-proxmox-lab-'))
    secret = ['']
    key = work / 'id_ed25519'
    run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', key])
    host_key = work / 'host_ed25519'
    run(['ssh-keygen', '-q', '-t', 'ed25519', '-N', '', '-f', host_key])
    known = work / 'known_hosts'
    known.write_text('[127.0.0.1]:' + str(SSH_PORT) + ' ' + Path(str(host_key) + '.pub').read_text())
    image = work / 'debian.qcow2'
    download(IMAGE_URL, image, 'sha512', IMAGE_SHA512)
    keyring = work / 'proxmox-archive-keyring.gpg'
    download(KEYRING_URL, keyring, 'sha256', KEYRING_SHA256)
    disk = work / 'pve.qcow2'
    run(['qemu-img', 'create', '-q', '-f', 'qcow2', '-F', 'qcow2', '-b', image, disk, '48G'])
    seed = work / 'seed'
    seed.mkdir()
    (seed / 'meta-data').write_text(yaml.safe_dump({'instance-id': HOST, 'local-hostname': HOST}))
    (seed / 'user-data').write_text('#cloud-config\n' + yaml.safe_dump({
        'hostname': HOST, 'fqdn': HOST + '.' + DOMAIN, 'manage_etc_hosts': False,
        # Debian's cloud images disable root login by default; disable_root:
        # false installs these keys for root as well as the default user.
        'ssh_authorized_keys': [Path(str(key) + '.pub').read_text().strip()],
        'disable_root': False, 'ssh_pwauth': False,
        'ssh_keys': {'ed25519_private': host_key.read_text(), 'ed25519_public': Path(str(host_key) + '.pub').read_text()},
        'write_files': [{'path': '/etc/hosts', 'content': '127.0.0.1 localhost\n' + GUEST_ADDRESS + ' ' + HOST + '.' + DOMAIN + ' ' + HOST + '\n'}],
        'growpart': {'mode': 'auto', 'devices': ['/']},
    }, sort_keys=False))
    run(['cloud-localds', work / 'seed.img', seed / 'user-data', seed / 'meta-data'])
    log = (work / 'console.log').open('wb')
    # Loopback-only forwarding: nothing in the lab is reachable off the runner.
    guest = subprocess.Popen(['qemu-system-x86_64', '-enable-kvm', '-cpu', 'host', '-smp', '4', '-m', '10240', '-nographic',
                              '-drive', f'file={disk},if=virtio,format=qcow2', '-drive', f'file={work / "seed.img"},if=virtio,format=raw',
                              '-netdev', f'user,id=net0,hostfwd=tcp:127.0.0.1:{SSH_PORT}-:22,hostfwd=tcp:127.0.0.1:{API_PORT}-:8006',
                              '-device', 'virtio-net-pci,netdev=net0'], stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT)

    def ssh(command, **kwargs):
        return run(['ssh', '-F', '/dev/null', '-i', key, '-p', SSH_PORT, '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=10',
                    '-o', 'StrictHostKeyChecking=yes', '-o', 'UserKnownHostsFile=' + str(known), 'root@127.0.0.1', command], **kwargs)

    def wait_ssh(timeout=900):
        deadline = time.monotonic() + timeout
        while True:
            try:
                ssh('true', capture_output=True, timeout=30)
                return
            except subprocess.SubprocessError:
                if time.monotonic() > deadline or guest.poll() is not None:
                    raise RuntimeError('The lab guest did not accept SSH')
                time.sleep(5)

    try:
        wait_ssh()
        nested = ssh('test -e /dev/kvm && echo kvm || echo none', capture_output=True, text=True).stdout.strip()
        print('Lab nested virtualization inside the Proxmox guest: ' + nested, flush=True)
        run(['scp', '-F', '/dev/null', '-i', key, '-P', SSH_PORT, '-o', 'StrictHostKeyChecking=yes', '-o', 'UserKnownHostsFile=' + str(known),
             keyring, 'root@127.0.0.1:/usr/share/keyrings/proxmox-archive-keyring.gpg'])
        ssh('cat > /etc/apt/sources.list.d/pve-install-repo.sources <<EOF\nTypes: deb\nURIs: http://download.proxmox.com/debian/pve\nSuites: trixie\n'
            'Components: pve-no-subscription\nSigned-By: /usr/share/keyrings/proxmox-archive-keyring.gpg\nEOF')
        # The cloud image never recorded a GRUB install device, so an upgraded
        # grub-pc refuses to configure non-interactively; name the virtio disk.
        ssh("echo 'grub-pc grub-pc/install_devices multiselect /dev/vda' | debconf-set-selections")
        apt = 'DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold'
        retry = 'for attempt in 1 2 3 4 5 6; do {0} && break; [ $attempt = 6 ] && exit 1; sleep 20; done'
        ssh(retry.format(apt + ' update && ' + apt + ' full-upgrade -y && ' + apt + ' install -y proxmox-default-kernel'), timeout=2400)
        # Detach the reboot so the SSH session returns before it drops.
        ssh('nohup sh -c "sleep 2; systemctl reboot" >/dev/null 2>&1 &', check=False, timeout=60)
        time.sleep(30)
        wait_ssh()
        ssh("echo 'postfix postfix/main_mailer_type select No configuration' | debconf-set-selections")
        ssh(retry.format(apt + ' update && ' + apt + ' install -y proxmox-ve postfix open-iscsi chrony'), timeout=2400)
        ssh(apt + ' remove -y os-prober || true')
        version = json.loads(ssh('pvesh get /version --output-format json', capture_output=True, text=True).stdout)
        print('Lab Proxmox VE version: ' + version.get('version', '?') + ' (release ' + version.get('release', '?') + ')', flush=True)
        # An isolated bridge and a directory datastore that accepts imports.
        ssh("printf '\\nauto vmbr0\\niface vmbr0 inet static\\n    address 192.168.100.1/24\\n    bridge-ports none\\n    bridge-stp off\\n    bridge-fd 0\\n' "
            '>> /etc/network/interfaces')
        # ifupdown2 can stay locked right after installation, so create the
        # isolated bridge with iproute2; the interfaces entry keeps it listed.
        ssh('ip link show vmbr0 >/dev/null 2>&1 || ip link add vmbr0 type bridge stp_state 0 forward_delay 0')
        ssh('ip address replace 192.168.100.1/24 dev vmbr0 && ip link set vmbr0 up && ip link show vmbr0 >/dev/null')
        ssh('pvesm set local --content images,iso,vztmpl,backup,snippets,import && install -d /var/lib/vz/import')
        run(['scp', '-F', '/dev/null', '-i', key, '-P', SSH_PORT, '-o', 'StrictHostKeyChecking=yes', '-o', 'UserKnownHostsFile=' + str(known),
             image, 'root@127.0.0.1:/var/lib/vz/import/debian-13-genericcloud-amd64.qcow2'])
        if nested != 'kvm':
            print('Lab note: no nested KVM inside the Proxmox guest; guests are created with hardware acceleration '
                  'that the provider workflow requests, so start is expected to need /dev/kvm.', flush=True)
        # A pre-existing guest Bareplane does not own must stay untouched.
        ssh('qm create 9000 --name unrelated-lab-guest --memory 128 --cores 1 --tags unrelated')
        unrelated = ssh('qm config 9000 | sha256sum', capture_output=True, text=True).stdout.split()[0]
        token = json.loads(ssh('pveum user token add root@pam bareplane --privsep 0 --output-format json', capture_output=True, text=True).stdout)
        secret[0] = token['value']
        ca = work / 'pve-root-ca.pem'
        run(['scp', '-F', '/dev/null', '-i', key, '-P', SSH_PORT, '-o', 'StrictHostKeyChecking=yes', '-o', 'UserKnownHostsFile=' + str(known),
             'root@127.0.0.1:/etc/pve/pve-root-ca.pem', ca])
        # Trust the lab's own CA on this disposable runner; Bareplane has no
        # insecure TLS bypass and must validate the real certificate.
        run(['sudo', 'cp', ca, '/usr/local/share/ca-certificates/bareplane-pve-lab.crt'])
        run(['sudo', 'update-ca-certificates'], capture_output=True)
        run(['sudo', 'sh', '-c', 'echo "127.0.0.1 ' + HOST + '.' + DOMAIN + ' ' + HOST + '" >> /etc/hosts'])
        wait_port(API_PORT)

        project = work / 'project'
        project.mkdir()
        bareplane = REPO / 'bin/bareplane'
        config = project / 'bareplane.yaml'
        run([bareplane, 'init', config])
        document = yaml.safe_load(config.read_text())
        document['metadata']['name'] = CLUSTER
        spec = document['spec']
        # The lab certificate names the node (pve-lab), not the FQDN, and
        # Bareplane and the provider both verify it strictly.
        spec['provider'] = {'type': 'proxmox', 'endpoint': f'https://{HOST}:{API_PORT}', 'targets': [HOST],
                            'proxmox': {'bridge': 'vmbr0', 'systemDatastore': 'local',
                                        'cloudImageFileID': 'local:import/debian-13-genericcloud-amd64.qcow2',
                                        'ssh': {'user': 'debian', 'publicKeyFile': str(key) + '.pub'}}}
        spec['nodes'] = [{'name': 'control', 'role': 'control-plane', 'count': 1, 'cpu': 1, 'memoryGB': 1, 'diskGB': 10}]
        config.write_text(yaml.safe_dump(document, sort_keys=False))
        environment = dict(os.environ, BAREPLANE_PROXMOX_TOKEN_ID=token['full-tokenid'], BAREPLANE_PROXMOX_TOKEN_SECRET=token['value'])

        def bareplane_run(*args, **kwargs):
            return run([bareplane, *args], env=environment, cwd=project, **kwargs)

        def terraform_plan():
            # Planning changes nothing, so retry it, and only it, when the
            # public provider registry times out. Apply is never retried.
            for attempt in range(4):
                result = subprocess.run([bareplane, 'terraform', 'plan', config], env=environment, cwd=project,
                                        capture_output=True, text=True, timeout=1200)
                if result.returncode == 0:
                    return result.stdout
                if 'Failed to query available provider packages' not in result.stdout + result.stderr or attempt == 3:
                    raise subprocess.CalledProcessError(result.returncode, result.args, result.stdout, result.stderr)
                print('Lab: provider registry timed out during plan; retrying', flush=True)
                time.sleep(20)

        bareplane_run('validate', config)
        # Doctor also checks prerequisites outside this lab; report it without gating.
        doctor = subprocess.run([bareplane, 'doctor', config], env=environment, cwd=project, capture_output=True, text=True, timeout=300)
        print('Lab doctor (exit ' + str(doctor.returncode) + '):\n' + doctor.stdout[-1500:], flush=True)
        bareplane_run('render', config)
        print(terraform_plan()[-1500:], flush=True)
        bareplane_run('terraform', 'apply', '--approve', CLUSTER, config, timeout=3600)
        # /cluster/resources reports status from pvestatd, which refreshes about
        # every ten seconds, so a guest started by apply can briefly read as
        # stopped. Poll for a bounded time instead of reading once.
        deadline = time.monotonic() + 120
        while True:
            guests = json.loads(ssh('pvesh get /cluster/resources --type vm --output-format json', capture_output=True, text=True).stdout)
            owned = [guest for guest in guests if guest.get('name') == CLUSTER + '-control-1']
            if len(owned) == 1 and owned[0].get('status') == 'running':
                break
            if time.monotonic() > deadline:
                print('Lab guests seen: ' + json.dumps([{key: guest.get(key) for key in ['vmid', 'name', 'status']} for guest in guests]), flush=True)
                raise RuntimeError('The applied plan did not create exactly one running owned guest')
            time.sleep(5)
        print('Lab owned guest: ' + json.dumps({key: owned[0].get(key) for key in ['vmid', 'name', 'status', 'maxmem', 'maxcpu']}), flush=True)
        replay = subprocess.run([bareplane, 'terraform', 'apply', '--approve', CLUSTER, config], env=environment, cwd=project,
                                capture_output=True, text=True, timeout=600)
        if replay.returncode == 0:
            raise RuntimeError('Bareplane replayed a consumed saved plan')
        rerun = terraform_plan()
        if 'No changes' not in rerun:
            print(rerun[-2000:], flush=True)
            raise RuntimeError('A rerun plan against the applied lab was not a no-op')
        discovered = bareplane_run('plan', config, capture_output=True, text=True).stdout
        print('Lab native discovery plan:\n' + discovered[-1500:], flush=True)
        if ssh('qm config 9000 | sha256sum', capture_output=True, text=True).stdout.split()[0] != unrelated:
            raise RuntimeError('The provider workflow changed an unrelated guest')
        print('Proxmox provider lab passed: real API discovery and doctor, attested Terraform plan and approved apply of one '
              'owned running guest, refusal to replay the consumed plan, a no-op rerun plan, and an untouched unrelated guest.', flush=True)
    except (subprocess.SubprocessError, RuntimeError, OSError) as error:
        for output in [getattr(error, 'stdout', None), getattr(error, 'stderr', None)]:
            if output:
                text = output.decode(errors='replace') if isinstance(output, bytes) else output
                # Redact anything token-shaped before publishing command output.
                print(text[-4000:].replace(secret[0], '[redacted]') if secret[0] else text[-4000:], flush=True)
        try:
            print('Lab console tail:\n' + (work / 'console.log').read_bytes()[-3000:].decode(errors='replace'), flush=True)
        except OSError:
            pass
        raise
    finally:
        guest.terminate()
        try:
            guest.wait(timeout=60)
        except subprocess.TimeoutExpired:
            guest.kill()
        log.close()
        shutil.rmtree(work, ignore_errors=True)


if __name__ == '__main__':
    sys.exit(main())
