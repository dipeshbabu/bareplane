"""Trino over the Bareplane Postgres catalog, with client isolation, on disposable KVM nodes."""

import base64
import time

import yaml

from component_acceptance import ComponentAcceptance
from fake_s3 import FakeS3Server

CLASS = 'lab-dynamic-csi'
POSTGRES = 'data-postgres'
NAMESPACE = 'data-trino'
SENTINEL = 'queried-through-trino'


def wait_for(predicate, message, timeout=600):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def run_trino_acceptance(kubectl, repository, work, ssh, names):
    ComponentAcceptance(kubectl, repository, 'cert-manager').install()
    postgres = ComponentAcceptance(kubectl, repository, 'postgres')
    command, api = postgres.command, postgres.api
    rendered = list(yaml.safe_load_all((repository / 'components/postgres/cluster.yaml').read_bytes()))
    store = next(obj for obj in rendered if obj['kind'] == 'ObjectStore')['spec']['configuration']
    bucket = store['destinationPath'][len('s3://'):].split('/', 1)[0]
    trino_payload = list(yaml.safe_load_all((repository / 'components/trino/resources.yaml').read_bytes()))
    coordinator = next(obj for obj in trino_payload if obj['kind'] == 'Deployment' and obj['metadata']['name'].endswith('coordinator'))
    container = coordinator['spec']['template']['spec']['containers'][0]
    image = container['image']
    credentials = next(variable['valueFrom']['secretKeyRef']['name'] for variable in container['env'] if variable['name'] == 'POSTGRES_USER')

    # Test-only stand-in class: pre-created local volumes for two instances.
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    for index, node in enumerate((names * 2)[:2]):
        directory = '/var/lib/bareplane-ci-volumes/trino-pg' + str(index)
        ssh(node, 'install -d -m 0700 ' + directory)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-trino-pg-' + str(index)),
            spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                      persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                      nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                          dict(key='kubernetes.io/hostname', operator='In', values=[node])])])))))

    with FakeS3Server(work / 'fake-s3', '192.0.2.1') as server:
        server.client().create_bucket(Bucket=bucket)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=POSTGRES)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=store['s3Credentials']['accessKeyId']['name'], namespace=POSTGRES),
                                              type='Opaque', stringData=dict(ACCESS_KEY_ID='disposable', ACCESS_SECRET_KEY='disposable')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=store['endpointCA']['name'], namespace=POSTGRES),
                                              type='Opaque', data={store['endpointCA']['key']: base64.b64encode(server.ca).decode()}))
        postgres.install()
        primary = api('get', 'cluster.postgresql.cnpg.io', 'bareplane-postgres', '-n', POSTGRES, '-o', 'json')['status']['currentPrimary']
        command('exec', primary, '-n', POSTGRES, '-c', 'postgres', '--', 'psql', '-v', 'ON_ERROR_STOP=1', '-d', 'app', '-tAq', '-c',
                "CREATE TABLE drill (value text NOT NULL); ALTER TABLE drill OWNER TO app; INSERT INTO drill VALUES ('" + SENTINEL + "')")
        # The documented pre-handoff step: copy the database credential into
        # the Trino namespace. Values stay in the disposable cluster.
        application = api('get', 'secret', 'bareplane-postgres-app', '-n', POSTGRES, '-o', 'json')['data']
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=credentials, namespace=NAMESPACE), type='Opaque',
                                              data=dict(username=application['username'], password=application['password'])))
        trino = ComponentAcceptance(kubectl, repository, 'trino')
        # The namespace already holds the pre-handoff credential Secret, so
        # create the Application directly instead of the empty-namespace guard.
        trino.api('create', '-f', '-', '-o', 'json', data=trino.app)
        trino.wait_application()

        def query(name, namespace, statement, expect_success=True):
            pod = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='v1', kind='Pod', metadata=dict(name=name, namespace=namespace),
                spec=dict(restartPolicy='Never', automountServiceAccountToken=False,
                          securityContext=dict(runAsNonRoot=True, runAsUser=1000, seccompProfile=dict(type='RuntimeDefault')),
                          tolerations=[dict(key='node-role.kubernetes.io/control-plane', operator='Exists', effect='NoSchedule')],
                          containers=[dict(name='client', image=image, command=['/usr/bin/trino', '--server', 'http://bareplane-trino.data-trino.svc:8080',
                                                                               '--user', 'drill', '--client-request-timeout', '30s', '--execute', statement],
                                           securityContext=dict(allowPrivilegeEscalation=False, capabilities=dict(drop=['ALL'])),
                                           resources=dict(requests=dict(cpu='50m', memory='256Mi'), limits=dict(memory='512Mi')))])))

            def finished():
                phase = api('get', 'pod', name, '-n', namespace, '-o', 'json').get('status', {}).get('phase')
                return phase if phase in {'Succeeded', 'Failed'} else None

            phase = wait_for(finished, 'Trino client ' + name + ' did not finish', timeout=300)
            output = command('logs', name, '-n', namespace, '--tail=40').decode(errors='replace')
            command('delete', '--raw=/api/v1/namespaces/' + namespace + '/pods/' + name, '-f', '-',
                    data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))
            if (phase == 'Succeeded') != expect_success:
                print('Disposable Trino client output: ' + output[-2000:], flush=True)
                raise RuntimeError('Trino client ' + name + ' finished ' + phase)
            return [line.strip().strip('"') for line in output.splitlines() if line.strip()]

        if query('workers', NAMESPACE, 'SELECT count(*) FROM system.runtime.nodes WHERE coordinator = false')[-1] != '1':
            raise RuntimeError('Trino coordinator did not register its worker')
        if query('tpch', NAMESPACE, 'SELECT count(*) FROM tpch.tiny.nation')[-1] != '25':
            raise RuntimeError('Trino did not execute a built-in catalog query')
        if query('catalog', NAMESPACE, 'SELECT value FROM postgresql.public.drill')[-1] != SENTINEL:
            raise RuntimeError('Trino did not read the row through the Postgres catalog')
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name='trino-outsider',
                                                                                              labels={'pod-security.kubernetes.io/enforce': 'restricted'})))
        query('outsider', 'trino-outsider', 'SELECT 1', expect_success=False)
        identity = trino.deployment_identity('bareplane-trino-coordinator')
        trino.refresh()
        if trino.deployment_identity('bareplane-trino-coordinator') != identity:
            raise RuntimeError('Unchanged reconciliation restarted the Trino coordinator')
    print('Argo-owned Trino passed worker registration, a built-in catalog query, a Postgres catalog read of a row written in the '
          'Bareplane database, refusal from an unlabelled namespace and identity-preserving refresh.', flush=True)
