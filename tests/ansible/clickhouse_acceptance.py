"""ClickHouse native off-host backup, restore and pod-replacement recovery on a disposable VM."""

import base64
import secrets
import time

import yaml

from component_acceptance import ComponentAcceptance
from fake_s3 import FakeS3Server

NAMESPACE = 'data-clickhouse'
CLASS = 'lab-dynamic-csi'
POD = 'bareplane-clickhouse-0'
ROWS = 1000


def wait_for(predicate, message, timeout=600):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def run_clickhouse_acceptance(kubectl, repository, work, ssh, names):
    component = ComponentAcceptance(kubectl, repository, 'clickhouse')
    command, api = component.command, component.api
    payload = list(yaml.safe_load_all((repository / 'components/clickhouse/resources.yaml').read_bytes()))
    server_xml = next(obj for obj in payload if obj['kind'] == 'ConfigMap')['data']['server.xml']
    endpoint = server_xml.split('<endpoint>', 1)[1].split('</endpoint>', 1)[0]
    bucket, prefix = endpoint.split('://', 1)[1].split('/', 1)[1].split('/', 1)
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    directory = '/var/lib/bareplane-ci-volumes/clickhouse0'
    ssh(names[0], 'install -d -m 0700 ' + directory)
    command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-clickhouse-0'),
        spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                  persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                  nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                      dict(key='kubernetes.io/hostname', operator='In', values=[names[0]])])])))))
    with FakeS3Server(work / 'fake-s3-clickhouse', '192.0.2.1') as server:
        objects = server.client()
        objects.create_bucket(Bucket=bucket)
        # Documented pre-handoff Secrets; values stay in the disposable cluster.
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='clickhouse-auth', namespace=NAMESPACE), type='Opaque',
                                              stringData=dict(password=secrets.token_urlsafe(24))))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='clickhouse-backup-s3', namespace=NAMESPACE), type='Opaque',
                                              stringData=dict(ACCESS_KEY_ID='disposable', ACCESS_SECRET_KEY='disposable')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='clickhouse-backup-ca', namespace=NAMESPACE), type='Opaque',
                                              data={'ca.crt': base64.b64encode(server.ca).decode()}))
        component.api('create', '-f', '-', '-o', 'json', data=component.app)
        component.wait_application()

        def sql(query):
            # The password comes from the pod's own Secret-backed variable.
            return command('exec', POD, '-n', NAMESPACE, '-c', 'clickhouse', '--', 'sh', '-c',
                           'CLICKHOUSE_PASSWORD="$BAREPLANE_CLICKHOUSE_PASSWORD" clickhouse-client --query "$1"', 'sql', query,
                           timeout=300).decode(errors='replace').strip()

        anonymous = command('exec', POD, '-n', NAMESPACE, '-c', 'clickhouse', '--', 'sh', '-c',
                            'clickhouse-client --query "SELECT 1" 2>&1; true').decode(errors='replace')
        if 'AUTHENTICATION_FAILED' not in anonymous and 'Authentication failed' not in anonymous:
            raise RuntimeError('ClickHouse accepted an unauthenticated query')
        sql('CREATE DATABASE drill')
        sql('CREATE TABLE drill.events (id UInt64, value String) ENGINE = MergeTree ORDER BY id')
        sql("INSERT INTO drill.events SELECT number, concat('event-', toString(number)) FROM numbers(" + str(ROWS) + ')')
        backup = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='batch/v1', kind='Job',
            metadata=dict(name='drill-backup', namespace=NAMESPACE),
            spec=api('get', 'cronjob', 'bareplane-clickhouse-backup', '-n', NAMESPACE, '-o', 'json')['spec']['jobTemplate']['spec']))

        def backed_up():
            status = api('get', 'job', 'drill-backup', '-n', NAMESPACE, '-o', 'json').get('status', {})
            if status.get('failed'):
                for pod in api('get', 'pods', '-n', NAMESPACE, '-l', 'job-name=drill-backup', '-o', 'json')['items'][:1]:
                    print('Disposable ClickHouse backup output: ' + command('logs', pod['metadata']['name'], '-n', NAMESPACE, '--tail=20')
                          .decode(errors='replace')[-2000:], flush=True)
                raise RuntimeError('The scheduled ClickHouse backup failed')
            return status.get('succeeded') == 1

        wait_for(backed_up, 'The scheduled ClickHouse backup did not finish')
        listed = objects.list_objects_v2(Bucket=bucket, Prefix=prefix + 'daily/').get('Contents', [])
        stamps = sorted({item['Key'][len(prefix + 'daily/'):].split('/', 1)[0] for item in listed})
        if len(stamps) != 1 or not any(item['Key'].endswith('.backup') for item in listed):
            raise RuntimeError('The backup was not written to the off-host bucket')
        sql('DROP TABLE drill.events SYNC')
        sql("RESTORE TABLE drill.events FROM Disk('backups_s3', 'daily/" + stamps[0] + "')")
        if sql('SELECT count() FROM drill.events') != str(ROWS) or sql('SELECT value FROM drill.events WHERE id = 999') != 'event-999':
            raise RuntimeError('Restoring from the off-host backup did not return every row')
        claim = api('get', 'pvc', 'data-' + POD, '-n', NAMESPACE, '-o', 'json')
        pod = api('get', 'pod', POD, '-n', NAMESPACE, '-o', 'json')
        command('delete', '--raw=/api/v1/namespaces/' + NAMESPACE + '/pods/' + POD, '-f', '-',
                data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))

        def replaced():
            current = api('get', 'pod', POD, '-n', NAMESPACE, '--ignore-not-found', '-o', 'json')
            return current and current['metadata']['uid'] != pod['metadata']['uid'] and any(
                condition.get('type') == 'Ready' and condition.get('status') == 'True' for condition in current.get('status', {}).get('conditions', []))

        wait_for(replaced, 'Deleted ClickHouse pod was not replaced and ready')
        if api('get', 'pvc', 'data-' + POD, '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != claim['metadata']['uid'] or \
                sql('SELECT count() FROM drill.events') != str(ROWS):
            raise RuntimeError('ClickHouse data did not survive pod replacement on its retained claim')
        command('delete', '--raw=/apis/batch/v1/namespaces/' + NAMESPACE + '/jobs/drill-backup?propagationPolicy=Background', '-f', '-',
                data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=backup['metadata']['uid'])))
        identity = api('get', 'statefulset', 'bareplane-clickhouse', '-n', NAMESPACE, '-o', 'json')['metadata']['uid']
        component.refresh()
        if api('get', 'statefulset', 'bareplane-clickhouse', '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != identity:
            raise RuntimeError('Unchanged reconciliation replaced the ClickHouse StatefulSet')
    print('Argo-owned ClickHouse refused an unauthenticated query, wrote a native backup of ' + str(ROWS) + ' rows to the TLS object '
          'store through its scheduled job, restored them after the table was dropped, kept them across pod replacement on its '
          'retained claim and preserved identity on refresh.', flush=True)
