"""Valkey (Redis-compatible) AOF durability and pod-replacement recovery on a disposable VM."""

import secrets
import time

from component_acceptance import ComponentAcceptance

NAMESPACE = 'data-redis'
CLASS = 'lab-dynamic-csi'
POD = 'bareplane-valkey-0'
KEYS = 200


def wait_for(predicate, message, timeout=600):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def run_redis_acceptance(kubectl, repository, ssh, names):
    component = ComponentAcceptance(kubectl, repository, 'redis')
    command, api = component.command, component.api
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    directory = '/var/lib/bareplane-ci-volumes/redis0'
    ssh(names[0], 'install -d -m 0700 ' + directory)
    command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-redis-0'),
        spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                  persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                  nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                      dict(key='kubernetes.io/hostname', operator='In', values=[names[0]])])])))))
    # The documented pre-handoff Secret. Its value stays in the disposable cluster.
    command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
    command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='valkey-auth', namespace=NAMESPACE), type='Opaque',
                                          stringData={'auth.conf': 'requirepass ' + secrets.token_urlsafe(24) + '\n'}))
    component.api('create', '-f', '-', '-o', 'json', data=component.app)
    component.wait_application()

    def cli(script):
        # Authenticate from the mounted Secret inside the pod; the password is
        # never placed on a command line or in test output.
        return command('exec', POD, '-n', NAMESPACE, '-c', 'valkey', '--', 'sh', '-c',
                       'export REDISCLI_AUTH="$(sed -n "s/^requirepass //p" /etc/valkey/auth/auth.conf)"; ' + script,
                       timeout=120).decode(errors='replace').strip()

    # valkey-cli may exit non-zero on an error reply; capture the reply itself.
    anonymous = command('exec', POD, '-n', NAMESPACE, '-c', 'valkey', '--', 'sh', '-c', 'valkey-cli SET anonymous 1 2>&1; true').decode(errors='replace')
    if 'NOAUTH' not in anonymous:
        raise RuntimeError('Valkey accepted an unauthenticated write')
    cli('for i in $(seq 1 ' + str(KEYS) + '); do echo "SET drill:$i value-$i"; done | valkey-cli --no-auth-warning >/dev/null')
    # WAITAOF returns only after the writes are fsynced to the append-only file.
    synced = cli('valkey-cli --no-auth-warning WAITAOF 1 0 5000').split()
    if not synced or synced[0] != '1':
        raise RuntimeError('Writes were not fsynced to the append-only file')
    claim = api('get', 'pvc', 'data-' + POD, '-n', NAMESPACE, '-o', 'json')
    pod = api('get', 'pod', POD, '-n', NAMESPACE, '-o', 'json')
    command('delete', '--raw=/api/v1/namespaces/' + NAMESPACE + '/pods/' + POD, '-f', '-',
            data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))

    def replaced():
        current = api('get', 'pod', POD, '-n', NAMESPACE, '--ignore-not-found', '-o', 'json')
        return current and current['metadata']['uid'] != pod['metadata']['uid'] and any(
            condition.get('type') == 'Ready' and condition.get('status') == 'True' for condition in current.get('status', {}).get('conditions', []))

    wait_for(replaced, 'Deleted Valkey pod was not replaced and ready')
    if api('get', 'pvc', 'data-' + POD, '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != claim['metadata']['uid']:
        raise RuntimeError('Valkey recovery replaced its retained claim')
    if cli('valkey-cli --no-auth-warning DBSIZE') != str(KEYS) or cli('valkey-cli --no-auth-warning GET drill:' + str(KEYS)) != 'value-' + str(KEYS):
        raise RuntimeError('Acknowledged writes did not survive pod replacement')
    if 'appendonlydir' not in cli('ls /data'):
        raise RuntimeError('Valkey did not keep its append-only file on the claim')
    identity = api('get', 'statefulset', 'bareplane-valkey', '-n', NAMESPACE, '-o', 'json')['metadata']['uid']
    component.refresh()
    if api('get', 'statefulset', 'bareplane-valkey', '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != identity:
        raise RuntimeError('Unchanged reconciliation replaced the Valkey StatefulSet')
    print('Argo-owned Valkey refused unauthenticated writes, fsynced ' + str(KEYS) + ' acknowledged writes with WAITAOF, '
          'came back on the same retained claim after pod deletion with every key intact, and kept its identity on refresh.', flush=True)
