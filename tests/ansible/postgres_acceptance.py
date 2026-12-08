"""CloudNativePG backup, WAL archive and restore drill on disposable KVM nodes."""

import base64
import json
import time

import yaml

from component_acceptance import ComponentAcceptance
from fake_s3 import FakeS3Server

NAMESPACE = 'data-postgres'
CLASS = 'lab-dynamic-csi'
SENTINEL = 'archived-after-base-backup'


def wait_for(predicate, message, timeout=600):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def drift(desired, live, path=''):
    """Paths where the live object lacks or differs from a desired value."""
    if isinstance(desired, dict) and isinstance(live, dict):
        return [item for key, value in desired.items() for item in drift(value, live.get(key), path + '/' + key)]
    if isinstance(desired, list) and isinstance(live, list) and len(desired) == len(live):
        return [item for index, value in enumerate(desired) for item in drift(value, live[index], path + '/' + str(index))]
    return [] if desired == live else [path]


def report_cluster_drift(api, rendered):
    # The Cluster spec carries only public fixture values and Secret names.
    try:
        desired = next(obj for obj in rendered if obj['kind'] == 'Cluster')
        live = api('get', 'cluster.postgresql.cnpg.io', desired['metadata']['name'], '-n', NAMESPACE, '-o', 'json')
        print('Disposable Cluster spec paths differing from Git: ' + json.dumps(drift(desired['spec'], live.get('spec', {}))), flush=True)
        print('Disposable Cluster field managers: ' + json.dumps([dict(manager=entry.get('manager'), operation=entry.get('operation'))
                                                                  for entry in live['metadata'].get('managedFields', [])]), flush=True)
    except (RuntimeError, KeyError, StopIteration):
        print('Disposable Cluster drift diagnostics unavailable.', flush=True)


def run_postgres_acceptance(kubectl, repository, work, ssh, names):
    certificates = ComponentAcceptance(kubectl, repository, 'cert-manager')
    certificates.install()
    component = ComponentAcceptance(kubectl, repository, 'postgres')
    command, api = component.command, component.api
    rendered = list(yaml.safe_load_all((repository / 'components/postgres/cluster.yaml').read_bytes()))
    store = next(obj for obj in rendered if obj['kind'] == 'ObjectStore')['spec']['configuration']
    bucket, prefix = store['destinationPath'][len('s3://'):].split('/', 1)
    credentials = store['s3Credentials']['accessKeyId']['name']
    ca_reference = store['endpointCA']

    # Test-only stand-in for an operator-managed class: pre-created local
    # volumes for two instances and one restore. It proves the database
    # contract, not a storage backend.
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    for index, node in enumerate((names * 3)[:3]):
        directory = '/var/lib/bareplane-ci-volumes/pv' + str(index)
        ssh(node, 'install -d -m 0700 ' + directory)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-postgres-' + str(index)),
            spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                      persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                      nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                          dict(key='kubernetes.io/hostname', operator='In', values=[node])])])))))

    with FakeS3Server(work / 'fake-s3', '192.0.2.1') as server:
        if not store['endpointURL'] == server.url:
            raise RuntimeError('Rendered backup endpoint does not match the disposable object store')
        objects = server.client()
        objects.create_bucket(Bucket=bucket)
        # The documented pre-handoff step: the namespace and credential
        # references exist before Argo creates the Cluster.
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=credentials, namespace=NAMESPACE),
                                              type='Opaque', stringData=dict(ACCESS_KEY_ID='disposable', ACCESS_SECRET_KEY='disposable')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=ca_reference['name'], namespace=NAMESPACE),
                                              type='Opaque', data={ca_reference['key']: base64.b64encode(server.ca).decode()}))
        component.create()
        try:
            component.wait_application()
        except RuntimeError:
            report_cluster_drift(api, rendered)
            raise
        cluster = api('get', 'cluster.postgresql.cnpg.io', 'bareplane-postgres', '-n', NAMESPACE, '-o', 'json')
        if cluster['status'].get('readyInstances') != 2:
            raise RuntimeError('Postgres did not report both instances ready')
        primary = cluster['status']['currentPrimary']

        def completed_backup():
            items = api('get', 'backup.postgresql.cnpg.io', '-n', NAMESPACE, '-o', 'json')['items']
            if any(item.get('status', {}).get('phase') == 'failed' for item in items):
                raise RuntimeError('Immediate Postgres base backup failed')
            return next((item for item in items if item.get('status', {}).get('phase') == 'completed'), None)

        backup = wait_for(completed_backup, 'Immediate Postgres base backup did not complete')
        if backup['spec'].get('method') != 'plugin' or not backup['metadata'].get('ownerReferences'):
            raise RuntimeError('Base backup did not come from the owned plugin schedule')
        base = objects.list_objects_v2(Bucket=bucket, Prefix=prefix + 'bareplane-postgres/base/').get('KeyCount', 0)
        if not base:
            raise RuntimeError('Base backup objects are missing from the off-host bucket')

        def sql(pod, statement):
            return command('exec', pod, '-n', NAMESPACE, '-c', 'postgres', '--', 'psql', '-v', 'ON_ERROR_STOP=1', '-tAq', '-c', statement,
                           timeout=60).decode().strip()

        sql(primary, "CREATE TABLE drill (value text NOT NULL); INSERT INTO drill VALUES ('" + SENTINEL + "')")
        segment = sql(primary, 'SELECT pg_walfile_name(pg_switch_wal())')
        wait_for(lambda: sql(primary, "SELECT coalesce(last_archived_wal, '') >= '" + segment + "' FROM pg_stat_archiver") == 't',
                 'Write after the base backup was not archived', timeout=300)
        archived = [item['Key'] for item in objects.list_objects_v2(Bucket=bucket, Prefix=prefix + 'bareplane-postgres/wals/').get('Contents', [])]
        if not any(segment in key for key in archived):
            raise RuntimeError('Switched WAL segment is missing from the off-host bucket')

        recovery = yaml.safe_load((repository / 'examples/postgres-recovery.yaml').read_bytes())
        command('create', '-f', '-', data=recovery)

        def restored():
            current = api('get', 'cluster.postgresql.cnpg.io', recovery['metadata']['name'], '-n', NAMESPACE, '-o', 'json')
            return current if current.get('status', {}).get('phase') == 'Cluster in healthy state' else None

        restored_cluster = wait_for(restored, 'Postgres restore from the object store did not become healthy')
        value = sql(restored_cluster['status']['currentPrimary'], 'SELECT value FROM drill')
        if value != SENTINEL:
            raise RuntimeError('Restored cluster lacks the row archived after the base backup')
        uid = cluster['metadata']['uid']
        component.refresh()
        if api('get', 'cluster.postgresql.cnpg.io', 'bareplane-postgres', '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != uid:
            raise RuntimeError('Unchanged reconciliation replaced the owned Postgres cluster')
    print('Argo-owned CloudNativePG passed two-instance health, an immediate plugin base backup to TLS object storage, '
          'WAL archiving of a later write, a documented restore into a new cluster and identity-preserving refresh.', flush=True)
