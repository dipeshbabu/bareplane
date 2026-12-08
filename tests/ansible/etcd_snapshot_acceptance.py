"""Disposable-VM acceptance for verified etcd snapshots and a restore drill.

The drill restores the fetched snapshot into a new single-member etcd bound to
loopback on a disposable control-plane guest. It never restores over the live cluster.
"""
import hashlib
import json
from pathlib import Path
import re
import subprocess


MARKER = 'before-snapshot-7f3a'

DRILL = r"""set -eu
work=/root/bareplane-restore-drill
image=$(awk '$1 == "image:" {print $2; exit}' "$1")
pid=
cleanup() {
  if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  if mountpoint -q "$work/image"; then ctr -n k8s.io images unmount --rm "$work/image" >/dev/null; fi
  rm -rf -- "$work"
}
trap cleanup EXIT
mkdir -p "$work/image"
mv /root/drill-snapshot.db "$work/snapshot.db"
ctr -n k8s.io images mount "$image" "$work/image" >/dev/null
bin="$work/image/usr/local/bin"
peer=http://127.0.0.1:23800
client=http://127.0.0.1:23790
"$bin/etcdutl" snapshot restore "$work/snapshot.db" --name drill --initial-cluster "drill=$peer" \
  --initial-advertise-peer-urls "$peer" --data-dir "$work/data" >/dev/null
"$bin/etcd" --name drill --data-dir "$work/data" --listen-client-urls "$client" --advertise-client-urls "$client" \
  --listen-peer-urls "$peer" --initial-advertise-peer-urls "$peer" --initial-cluster "drill=$peer" >"$work/etcd.log" 2>&1 &
pid=$!
ready=0
for attempt in $(seq 60); do
  if "$bin/etcdctl" --endpoints "$client" endpoint health >/dev/null 2>&1; then ready=1; break; fi
  sleep 1
done
if [ "$ready" != 1 ]; then tail -n 40 "$work/etcd.log"; exit 1; fi
members=$("$bin/etcdctl" --endpoints "$client" member list | wc -l)
if [ "$members" != 1 ]; then echo "restored cluster has $members members"; exit 1; fi
"$bin/etcdctl" --endpoints "$client" get /registry/configmaps/default/bareplane-restore-marker --print-value-only | grep -a -q "$2"
after=$("$bin/etcdctl" --endpoints "$client" get /registry/configmaps/default/bareplane-after-snapshot --keys-only)
if [ -n "$after" ]; then echo "restore is not point-in-time"; exit 1; fi
echo restored-single-member-ok
"""


def run_etcd_snapshot_acceptance(run, repo, config_path, trust, names, ssh, apply_command):
    kubectl = ['kubectl', '--kubeconfig', str(trust / 'admin.conf'), '--request-timeout=10s']
    snapshots = trust / 'etcd-snapshots'
    run(kubectl + ['create', 'configmap', 'bareplane-restore-marker', '--from-literal=marker=' + MARKER])

    wrong = subprocess.run([str(repo / 'bin/bareplane'), 'bootstrap', 'etcd-snapshot', '--approve', 'other', str(config_path)],
                           capture_output=True, text=True, timeout=300)
    if wrong.returncode == 0 or (snapshots.exists() and any(snapshots.iterdir())):
        raise RuntimeError('A mismatched snapshot approval was accepted or left data behind')

    command = [repo / 'bin/bareplane', 'bootstrap', 'etcd-snapshot', '--approve', 'lab', config_path]
    output = run(command, capture_output=True, text=True).stdout
    print(output, flush=True)
    match = re.search(r'^snapshot: (.+)$', output, re.M)
    if not match:
        raise RuntimeError('Snapshot command did not report its private path')
    snapshot = Path(match.group(1))
    record = json.loads((snapshot.parent / 'snapshot.json').read_text())
    data = snapshot.read_bytes()
    if (record['cluster'] != 'lab' or record['restore_verified'] is not True or record['member'] != names[0]
            or hashlib.sha256(data).hexdigest() != record['sha256'] or int(record['size']) != len(data)
            or int(record['revision']) <= 0 or int(record['total_keys']) <= 0):
        raise RuntimeError('Snapshot metadata does not match the fetched snapshot')
    for path in [snapshot, snapshot.parent / 'snapshot.json']:
        if path.stat().st_mode & 0o777 != 0o600:
            raise RuntimeError('Snapshot files are not owner-only')
    if snapshot.parent.stat().st_mode & 0o777 != 0o700 or (trust / '.operation.lock').exists():
        raise RuntimeError('Snapshot directory is not private or the operation lock remained')
    for name in names:
        if name.startswith('lab-control'):
            ssh(name, 'test ! -e /var/lib/bareplane/etcd-snapshot && test "$(ls -A /var/lib/etcd)" = member')

    run(kubectl + ['create', 'configmap', 'bareplane-after-snapshot', '--from-literal=marker=after-snapshot'])
    # The drill runs on a control plane so the pinned etcd image is present,
    # but on loopback-only ports separate from the live member.
    drill_node = names[1] if len(names) > 1 else names[0]
    ssh(drill_node, 'umask 077 && cat > /root/drill-snapshot.db', input=data)
    restored = ssh(drill_node, 'sh -s -- /etc/kubernetes/manifests/etcd.yaml ' + MARKER,
                   input=DRILL.encode(), capture_output=True).stdout.decode()
    if 'restored-single-member-ok' not in restored:
        print(restored[-4000:], flush=True)
        raise RuntimeError('Snapshot did not restore into a new single-member etcd')
    ssh(drill_node, 'test ! -e /root/bareplane-restore-drill && test ! -e /root/drill-snapshot.db')

    run(kubectl + ['get', 'configmap', 'bareplane-after-snapshot'])
    repeat = run(apply_command, capture_output=True, text=True).stdout
    if re.findall(r'^PASS\s+(\S+)', repeat, re.M) != ['health']:
        raise RuntimeError('Cluster health did not pass after the snapshot and restore drill')
    print('Verified etcd snapshot restored point-in-time into a new single-member etcd; '
          'the live cluster stayed healthy and no node copies remained.', flush=True)
