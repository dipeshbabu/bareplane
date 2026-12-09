"""The whole `data` profile converged in one disposable cluster, with a cross-component flow."""

import base64
import json
import secrets
import time
import urllib.parse

import yaml

from component_acceptance import ComponentAcceptance
from fake_s3 import FakeS3Server

CLASS = 'lab-dynamic-csi'
SENTINEL = 'written-by-airflow'
PIPELINE = '''from datetime import datetime

from airflow.sdk import Connection, dag, task


@dag(dag_id="bareplane_pipeline", schedule=None, start_date=datetime(2026, 1, 1), catchup=False)
def bareplane_pipeline():
    @task
    def publish():
        import psycopg2

        target = Connection.get("bareplane_app")
        with psycopg2.connect(host=target.host, port=target.port, user=target.login, password=target.password,
                              dbname=target.schema) as connection:
            with connection.cursor() as cursor:
                cursor.execute("CREATE TABLE IF NOT EXISTS pipeline (value text NOT NULL)")
                cursor.execute("INSERT INTO pipeline VALUES ('written-by-airflow')")

    publish()


bareplane_pipeline()
'''


def wait_for(predicate, message, timeout=900):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(5)


def run_data_profile_acceptance(kubectl, repository, work, ssh, names):
    component = {name: ComponentAcceptance(kubectl, repository, name, profile='data')
                 for name in ['cert-manager', 'postgres', 'kafka', 'trino', 'spark', 'airflow']}
    postgres = component['postgres']
    command, api = postgres.command, postgres.api
    rendered = list(yaml.safe_load_all((repository / 'components/postgres/cluster.yaml').read_bytes()))
    store = next(obj for obj in rendered if obj['kind'] == 'ObjectStore')['spec']['configuration']
    bucket = store['destinationPath'][len('s3://'):].split('/', 1)[0]
    # Test-only stand-in class: pre-created local volumes for two Postgres
    # instances and one Kafka node. The storage contract check is proved by
    # the existing-class job against a dynamic class and is not applied here.
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    for index, node in enumerate((names * 4)[:4]):
        directory = '/var/lib/bareplane-ci-volumes/data' + str(index)
        ssh(node, 'install -d -m 0700 ' + directory)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-data-' + str(index)),
            spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                      persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                      nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                          dict(key='kubernetes.io/hostname', operator='In', values=[node])])])))))

    with FakeS3Server(work / 'fake-s3-data', '192.0.2.1') as server:
        server.client().create_bucket(Bucket=bucket)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name='data-postgres')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=store['s3Credentials']['accessKeyId']['name'], namespace='data-postgres'),
                                              type='Opaque', stringData=dict(ACCESS_KEY_ID='disposable', ACCESS_SECRET_KEY='disposable')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name=store['endpointCA']['name'], namespace='data-postgres'),
                                              type='Opaque', data={store['endpointCA']['key']: base64.b64encode(server.ca).decode()}))
        component['cert-manager'].install()
        postgres.install()
        primary = api('get', 'cluster.postgresql.cnpg.io', 'bareplane-postgres', '-n', 'data-postgres', '-o', 'json')['status']['currentPrimary']
        command('exec', primary, '-n', 'data-postgres', '-c', 'postgres', '--', 'psql', '-v', 'ON_ERROR_STOP=1', '-tAq', '-c',
                'CREATE DATABASE airflow OWNER app', timeout=60)
        application = api('get', 'secret', 'bareplane-postgres-app', '-n', 'data-postgres', '-o', 'json')['data']
        user, password = (base64.b64decode(application[key]).decode() for key in ['username', 'password'])
        quoted = urllib.parse.quote(user, safe='') + ':' + urllib.parse.quote(password, safe='')
        host = 'bareplane-postgres-rw.data-postgres.svc:5432'
        # Documented pre-handoff inputs for the components that need them.
        for namespace in ['data-trino', 'data-airflow']:
            command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=namespace)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='trino-postgres', namespace='data-trino'), type='Opaque',
                                              data=dict(username=application['username'], password=application['password'])))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='airflow-runtime', namespace='data-airflow'), type='Opaque',
            stringData={'connection': 'postgresql+psycopg2://' + quoted + '@' + host + '/airflow',
                        'fernet-key': base64.urlsafe_b64encode(secrets.token_bytes(32)).decode(), 'jwt-secret': secrets.token_urlsafe(32),
                        'api-secret-key': secrets.token_urlsafe(32), 'admin-username': 'bareplane-admin', 'admin-password': secrets.token_urlsafe(18)}))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='ConfigMap', metadata=dict(name='airflow-dags', namespace='data-airflow'),
                                              data={'bareplane_pipeline.py': PIPELINE}))
        component['kafka'].install()
        component['spark'].install()
        for name in ['trino', 'airflow']:
            # Their namespaces already hold the pre-handoff inputs.
            component[name].api('create', '-f', '-', '-o', 'json', data=component[name].app)
            component[name].wait_application()
        statuses = {name: api('get', 'application', 'lab-' + name, '-n', 'argocd', '-o', 'json')['status'] for name in component}
        if any(status['sync']['status'] != 'Synced' or status['health']['status'] != 'Healthy' for status in statuses.values()):
            raise RuntimeError('Not every data profile Application converged together')

        command('create', '-f', '-', data=dict(apiVersion='kafka.strimzi.io/v1', kind='KafkaTopic',
            metadata=dict(name='profile-events', namespace='data-kafka', labels={'strimzi.io/cluster': 'bareplane-kafka'}), spec=dict(partitions=1, replicas=1)))
        wait_for(lambda: any(condition.get('type') == 'Ready' and condition.get('status') == 'True' for condition in
                             api('get', 'kafkatopic.kafka.strimzi.io', 'profile-events', '-n', 'data-kafka', '-o', 'json').get('status', {}).get('conditions', [])),
                 'Kafka topic did not become ready in the converged profile')

        command('create', '-f', '-', data=yaml.safe_load((repository / 'examples/spark-pi-job.yaml').read_bytes()))
        def spark_succeeded():
            status = api('get', 'job', 'spark-pi', '-n', 'data-spark', '-o', 'json').get('status', {})
            if status.get('failed'):
                raise RuntimeError('SparkPi failed in the converged profile')
            return status.get('succeeded') == 1

        wait_for(spark_succeeded, 'SparkPi did not finish in the converged profile')

        def cli(*args):
            return command('exec', 'deployment/bareplane-airflow-scheduler', '-n', 'data-airflow', '--', 'airflow', *args, timeout=120).decode(errors='replace')

        cli('connections', 'add', 'bareplane_app', '--conn-uri', 'postgresql://' + quoted + '@' + host + '/app')
        wait_for(lambda: 'bareplane_pipeline' in cli('dags', 'list', '--output', 'json'), 'The pipeline DAG was not parsed', timeout=600)
        cli('dags', 'unpause', 'bareplane_pipeline')
        cli('dags', 'trigger', 'bareplane_pipeline', '--run-id', 'profile-1')

        def pipeline_succeeded():
            output = cli('dags', 'list-runs', 'bareplane_pipeline', '--output', 'json')
            runs = json.loads(output[output.find('['):output.rfind(']') + 1]) if '[' in output else []
            state = next((run['state'] for run in runs if run['run_id'] == 'profile-1'), None)
            if state == 'failed':
                raise RuntimeError('The Airflow pipeline run failed')
            return state == 'success'

        wait_for(pipeline_succeeded, 'The Airflow pipeline run did not succeed', timeout=600)
        trino = next(obj for obj in yaml.safe_load_all((repository / 'components/trino/resources.yaml').read_bytes()) if obj['kind'] == 'Deployment')
        image = trino['spec']['template']['spec']['containers'][0]['image']
        query = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='v1', kind='Pod', metadata=dict(name='profile-query', namespace='data-trino'),
            spec=dict(restartPolicy='Never', automountServiceAccountToken=False,
                      securityContext=dict(runAsNonRoot=True, runAsUser=1000, seccompProfile=dict(type='RuntimeDefault')),
                      tolerations=[dict(key='node-role.kubernetes.io/control-plane', operator='Exists', effect='NoSchedule')],
                      containers=[dict(name='client', image=image, command=['/usr/bin/trino', '--server', 'http://bareplane-trino.data-trino.svc:8080',
                                                                           '--user', 'profile', '--execute', 'SELECT value FROM postgresql.public.pipeline'],
                                       securityContext=dict(allowPrivilegeEscalation=False, capabilities=dict(drop=['ALL'])),
                                       resources=dict(requests=dict(cpu='10m', memory='256Mi'), limits=dict(memory='512Mi')))])))
        phase = wait_for(lambda: (lambda value: value if value in {'Succeeded', 'Failed'} else None)(
            api('get', 'pod', 'profile-query', '-n', 'data-trino', '-o', 'json').get('status', {}).get('phase')), 'Trino query did not finish', timeout=300)
        output = command('logs', 'profile-query', '-n', 'data-trino', '--tail=10').decode(errors='replace')
        command('delete', '--raw=/api/v1/namespaces/data-trino/pods/profile-query', '-f', '-',
                data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=query['metadata']['uid'])))
        if phase != 'Succeeded' or SENTINEL not in output:
            print('Disposable profile query output: ' + output[-1500:], flush=True)
            raise RuntimeError('Trino did not read the row the Airflow pipeline wrote into Postgres')
    print('The data profile converged in one cluster: cert-manager, Postgres, Kafka, Spark, Trino and Airflow were all Synced and '
          'Healthy together; a Kafka topic became ready, SparkPi succeeded, and an Airflow task wrote a row into Postgres through an '
          'Airflow Connection that Trino then read through its catalog.', flush=True)
