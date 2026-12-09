"""Airflow on the Bareplane Postgres metadata database, on disposable KVM nodes."""

import base64
import json
import secrets
import time
import urllib.parse

import yaml

from component_acceptance import ComponentAcceptance
from postgres_dependency import application_credentials, bareplane_postgres, psql

NAMESPACE = 'data-airflow'
DAG = '''from datetime import datetime

from airflow.sdk import dag, task


@dag(dag_id="bareplane_drill", schedule=None, start_date=datetime(2026, 1, 1), catchup=False)
def bareplane_drill():
    @task
    def compute():
        return sum(range(10))

    @task
    def verify(total):
        if total != 45:
            raise ValueError("unexpected total")

    verify(compute())


bareplane_drill()
'''
CLIENT = '''import json, os, sys, urllib.error, urllib.request
base = "http://bareplane-airflow-api.data-airflow.svc:8080"
def call(path, data=None, token=None):
    request = urllib.request.Request(base + path, data=json.dumps(data).encode() if data is not None else None,
                                     headers={"Content-Type": "application/json", **({"Authorization": "Bearer " + token} if token else {})})
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            return response.status, json.loads(response.read() or b"null")
    except urllib.error.HTTPError as error:
        return error.code, None
anonymous, _ = call("/api/v2/dags/bareplane_drill/dagRuns")
status, body = call("/auth/token", {"username": os.environ["ADMIN_USERNAME"], "password": os.environ["ADMIN_PASSWORD"]})
token = (body or {}).get("access_token")
runs_status, runs = call("/api/v2/dags/bareplane_drill/dagRuns", token=token) if token else (None, None)
print(json.dumps({"anonymous": anonymous, "token": status, "runs": runs_status,
                  "states": sorted((run["dag_run_id"], run["state"]) for run in (runs or {}).get("dag_runs", []))}))
'''


def wait_for(predicate, message, timeout=600):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(5)


def run_airflow_acceptance(kubectl, repository, work, ssh, names):
    with bareplane_postgres(kubectl, repository, work, ssh, names, 'airflow-pg') as (postgres, primary):
        command, api = postgres.command, postgres.api
        psql(postgres, primary, 'CREATE DATABASE airflow OWNER app')
        user, password = application_credentials(postgres)
        admin = secrets.token_urlsafe(18)
        # The documented pre-handoff step: the runtime Secret exists before
        # Argo creates the workloads. Values stay in the disposable cluster.
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='airflow-runtime', namespace=NAMESPACE), type='Opaque',
            stringData={'connection': 'postgresql+psycopg2://' + urllib.parse.quote(user, safe='') + ':' + urllib.parse.quote(password, safe='')
                        + '@bareplane-postgres-rw.data-postgres.svc:5432/airflow',
                        'fernet-key': base64.urlsafe_b64encode(secrets.token_bytes(32)).decode(), 'jwt-secret': secrets.token_urlsafe(32),
                        'api-secret-key': secrets.token_urlsafe(32), 'admin-username': 'bareplane-admin', 'admin-password': admin}))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='ConfigMap', metadata=dict(name='airflow-dags', namespace=NAMESPACE),
                                              data={'bareplane_drill.py': DAG}))
        airflow = ComponentAcceptance(kubectl, repository, 'airflow')
        image = next(obj for obj in yaml.safe_load_all((repository / 'components/airflow/resources.yaml').read_bytes())
                     if obj['kind'] == 'Deployment')['spec']['template']['spec']['containers'][0]['image']
        # The namespace already holds the pre-handoff runtime Secret and DAGs,
        # so create the Application directly instead of the empty-namespace guard.
        airflow.api('create', '-f', '-', '-o', 'json', data=airflow.app)
        airflow.wait_application()

        def cli(*args, timeout=120):
            return command('exec', 'deployment/bareplane-airflow-scheduler', '-n', NAMESPACE, '--', 'airflow', *args, timeout=timeout).decode(errors='replace')

        try:
            wait_for(lambda: 'bareplane_drill' in cli('dags', 'list', '--output', 'json'), 'The DAG processor did not parse the drill DAG')
        except RuntimeError:
            # Public fixture state only: import errors of the drill DAG, pod
            # restart counts and the DAG processor's own error lines.
            print('Disposable Airflow import errors: ' + cli('dags', 'list-import-errors', '--output', 'json')[-3000:], flush=True)
            for pod in api('get', 'pods', '-n', NAMESPACE, '-o', 'json')['items']:
                print('Disposable Airflow pod: ' + json.dumps(dict(name=pod['metadata']['name'], phase=pod.get('status', {}).get('phase'),
                      restarts=[status.get('restartCount') for status in pod.get('status', {}).get('containerStatuses', [])],
                      waiting=[status.get('state', {}).get('waiting', {}).get('reason') for status in pod.get('status', {}).get('containerStatuses', [])])), flush=True)
            log = command('logs', 'deployment/bareplane-airflow-dag-processor', '-n', NAMESPACE, '--tail=400').decode(errors='replace').splitlines()
            print('Disposable Airflow DAG processor errors: ' + '\n'.join(line[:400] for line in log
                  if 'ERROR' in line or 'Error' in line or 'bundle' in line.lower() or 'bareplane_drill' in line)[-4000:], flush=True)
            print('Disposable Airflow DAG folder: ' + command('exec', 'deployment/bareplane-airflow-dag-processor', '-n', NAMESPACE, '--',
                                                             'ls', '-laL', '/opt/airflow/dag-source/..data').decode(errors='replace'), flush=True)
            raise
        cli('dags', 'unpause', 'bareplane_drill')

        def run_state(run_id):
            output = cli('dags', 'list-runs', 'bareplane_drill', '--output', 'json')
            # The CLI may log warnings before its JSON document.
            runs = json.loads(output[output.find('['):output.rfind(']') + 1]) if '[' in output else []
            state = next((run['state'] for run in runs if run['run_id'] == run_id), None)
            if state == 'failed':
                raise RuntimeError('Airflow drill run ' + run_id + ' failed')
            return state == 'success'

        cli('dags', 'trigger', 'bareplane_drill', '--run-id', 'drill-1')
        wait_for(lambda: run_state('drill-1'), 'The first drill run did not succeed')

        def api_client(name, namespace):
            pod = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='v1', kind='Pod', metadata=dict(name=name, namespace=namespace),
                spec=dict(restartPolicy='Never', automountServiceAccountToken=False,
                          securityContext=dict(runAsNonRoot=True, runAsUser=50000, seccompProfile=dict(type='RuntimeDefault')),
                          tolerations=[dict(key='node-role.kubernetes.io/control-plane', operator='Exists', effect='NoSchedule')],
                          containers=[dict(name='client', image=image, command=['python3', '-c', CLIENT],
                                           env=[dict(name='ADMIN_USERNAME', value='bareplane-admin'), dict(name='ADMIN_PASSWORD', value=admin)],
                                           securityContext=dict(allowPrivilegeEscalation=False, capabilities=dict(drop=['ALL'])),
                                           resources=dict(requests=dict(cpu='10m', memory='128Mi'), limits=dict(memory='256Mi')))])))

            def finished():
                phase = api('get', 'pod', name, '-n', namespace, '-o', 'json').get('status', {}).get('phase')
                return phase if phase in {'Succeeded', 'Failed'} else None

            try:
                phase = wait_for(finished, 'Airflow API client did not finish', timeout=300)
            except RuntimeError:
                status = api('get', 'pod', name, '-n', namespace, '-o', 'json').get('status', {})
                print('Disposable Airflow client status: ' + json.dumps(dict(phase=status.get('phase'), conditions=[
                    {key: condition.get(key) for key in ['type', 'status', 'reason']} for condition in status.get('conditions', [])],
                    containers=[item.get('state') for item in status.get('containerStatuses', [])])), flush=True)
                raise
            output = command('logs', name, '-n', namespace, '--tail=5').decode(errors='replace').strip().splitlines()
            command('delete', '--raw=/api/v1/namespaces/' + namespace + '/pods/' + name, '-f', '-',
                    data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))
            return phase, (json.loads(output[-1]) if phase == 'Succeeded' and output else None)

        phase, result = api_client('api-client', NAMESPACE)
        if phase != 'Succeeded' or result['anonymous'] != 401 or result['token'] != 201 or result['runs'] != 200 \
                or ['drill-1', 'success'] not in [list(item) for item in result['states']]:
            print('Disposable Airflow API summary: ' + json.dumps(result), flush=True)
            raise RuntimeError('Airflow API did not require authentication and report the drill run')
        scheduler = api('get', 'pods', '-n', NAMESPACE, '-l', 'app.kubernetes.io/component=scheduler', '-o', 'json')['items'][0]
        command('delete', '--raw=/api/v1/namespaces/' + NAMESPACE + '/pods/' + scheduler['metadata']['name'], '-f', '-',
                data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=scheduler['metadata']['uid'])))

        def replaced():
            pods = api('get', 'pods', '-n', NAMESPACE, '-l', 'app.kubernetes.io/component=scheduler', '-o', 'json')['items']
            return any(pod['metadata']['uid'] != scheduler['metadata']['uid'] and pod.get('status', {}).get('phase') == 'Running'
                       and all(status.get('ready') for status in pod['status'].get('containerStatuses', [])) for pod in pods)

        wait_for(replaced, 'Deleted Airflow scheduler was not replaced')
        if not run_state('drill-1'):
            raise RuntimeError('Run history did not survive the scheduler replacement')
        cli('dags', 'trigger', 'bareplane_drill', '--run-id', 'drill-2')
        wait_for(lambda: run_state('drill-2'), 'A run after scheduler replacement did not succeed')
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name='airflow-outsider',
                                                                                              labels={'pod-security.kubernetes.io/enforce': 'restricted'})))
        phase, _ = api_client('outsider', 'airflow-outsider')
        if phase != 'Failed':
            raise RuntimeError('An unlabelled namespace reached the Airflow API')
        identity = airflow.deployment_identity('bareplane-airflow-api-server')
        airflow.refresh()
        if airflow.deployment_identity('bareplane-airflow-api-server') != identity:
            raise RuntimeError('Unchanged reconciliation restarted the Airflow API server')
    print('Argo-owned Airflow migrated its Postgres metadata through the sync hook, parsed and ran a TaskFlow DAG, required token '
          'authentication on its API, kept run history across scheduler replacement, ran again, refused an unlabelled namespace '
          'and preserved identity on refresh.', flush=True)
