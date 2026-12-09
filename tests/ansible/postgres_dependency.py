"""Install the Bareplane Postgres component as a dependency of a data drill."""

import base64
import contextlib

import yaml

from component_acceptance import ComponentAcceptance
from fake_s3 import FakeS3Server

CLASS = 'lab-dynamic-csi'
NAMESPACE = 'data-postgres'


@contextlib.contextmanager
def bareplane_postgres(kubectl, repository, work, ssh, names, prefix, volumes=2):
    """Yield the installed Postgres ComponentAcceptance and its primary pod.

    Uses a test-only class of pre-created local volumes and a disposable TLS
    object store, exactly as the Postgres backup drill does.
    """
    ComponentAcceptance(kubectl, repository, 'cert-manager').install()
    postgres = ComponentAcceptance(kubectl, repository, 'postgres')
    command, api = postgres.command, postgres.api
    rendered = list(yaml.safe_load_all((repository / 'components/postgres/cluster.yaml').read_bytes()))
    store = next(obj for obj in rendered if obj['kind'] == 'ObjectStore')['spec']['configuration']
    bucket = store['destinationPath'][len('s3://'):].split('/', 1)[0]
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    for index, node in enumerate((names * volumes)[:volumes]):
        directory = '/var/lib/bareplane-ci-volumes/' + prefix + str(index)
        ssh(node, 'install -d -m 0700 ' + directory)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-' + prefix + '-' + str(index)),
            spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                      persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                      nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                          dict(key='kubernetes.io/hostname', operator='In', values=[node])])])))))
    with FakeS3Server(work / ('fake-s3-' + prefix), '192.0.2.1') as server:
        server.client().create_bucket(Bucket=bucket)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=store['s3Credentials']['accessKeyId']['name'], namespace=NAMESPACE),
                                              type='Opaque', stringData=dict(ACCESS_KEY_ID='disposable', ACCESS_SECRET_KEY='disposable')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=store['endpointCA']['name'], namespace=NAMESPACE),
                                              type='Opaque', data={store['endpointCA']['key']: base64.b64encode(server.ca).decode()}))
        postgres.install()
        primary = api('get', 'cluster.postgresql.cnpg.io', 'bareplane-postgres', '-n', NAMESPACE, '-o', 'json')['status']['currentPrimary']
        yield postgres, primary


def psql(postgres, primary, statement, database='postgres'):
    return postgres.command('exec', primary, '-n', NAMESPACE, '-c', 'postgres', '--', 'psql', '-v', 'ON_ERROR_STOP=1', '-d', database,
                            '-tAq', '-c', statement, timeout=60).decode().strip()


def application_credentials(postgres):
    data = postgres.api('get', 'secret', 'bareplane-postgres-app', '-n', NAMESPACE, '-o', 'json')['data']
    return base64.b64decode(data['username']).decode(), base64.b64decode(data['password']).decode()
