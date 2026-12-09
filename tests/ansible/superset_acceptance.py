"""Superset over Trino over the Bareplane Postgres, with a CI-built image, on a disposable VM."""

import base64
import copy
import json
import secrets
import subprocess
import time
import urllib.parse

import yaml

from component_acceptance import ComponentAcceptance
from postgres_dependency import application_credentials, bareplane_postgres, psql

NAMESPACE = 'data-superset'
LOCAL_IMAGE = 'bareplane.local/superset:ci'
SENTINEL = 'charted-through-superset'
CLIENT = '''import json, os, sys, requests
base = "http://bareplane-superset.data-superset.svc:8088"
summary = {"anonymous": requests.get(base + "/api/v1/database/", timeout=30).status_code}
session = requests.Session()
login = session.post(base + "/api/v1/security/login", json={"username": os.environ["ADMIN_USERNAME"], "password": os.environ["ADMIN_PASSWORD"],
                     "provider": "db", "refresh": False}, timeout=60)
summary["login"] = login.status_code
token = login.json().get("access_token") if login.ok else None
if token:
    session.headers["Authorization"] = "Bearer " + token
    csrf = session.get(base + "/api/v1/security/csrf_token/", timeout=30)
    session.headers.update({"X-CSRFToken": csrf.json().get("result", ""), "Referer": base})
    database = session.post(base + "/api/v1/database/", json={"database_name": "bareplane-trino", "expose_in_sqllab": True,
                            "sqlalchemy_uri": "trino://superset@bareplane-trino.data-trino.svc:8080/postgresql"}, timeout=120)
    summary["database"] = database.status_code
    if database.ok:
        result = session.post(base + "/api/v1/sqllab/execute/", json={"database_id": database.json()["id"], "schema": "public",
                              "sql": "SELECT value FROM public.drill", "runAsync": False, "client_id": "drill01"}, timeout=180)
        summary["query"] = result.status_code
        summary["rows"] = [row.get("value") for row in (result.json().get("data") or [])] if result.ok else result.text[:400]
print(json.dumps(summary))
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


def import_built_image(repository, ssh, names):
    """Build images/superset on the runner and import it into each node's containerd."""
    subprocess.run(['docker', 'build', '--pull', '-t', LOCAL_IMAGE, str(repository / 'images/superset')], check=True, timeout=1800)
    for node in names:
        saved = subprocess.Popen(['docker', 'save', LOCAL_IMAGE], stdout=subprocess.PIPE)
        ssh(node, 'ctr -n k8s.io images import --all-platforms -', stdin=saved.stdout)
        if saved.wait(timeout=600):
            raise RuntimeError('Saving the built Superset image failed')
    # bareplane.local names a registry host, so containerd keeps the name as is.
    listing = ssh(names[0], 'ctr -n k8s.io images ls', capture_output=True, text=True).stdout
    digest = next((field for line in listing.splitlines() if line.split() and line.split()[0] == LOCAL_IMAGE
                   for field in line.split() if field.startswith('sha256:')), None)
    if not digest:
        raise RuntimeError('The imported Superset image has no digest')
    return digest


def run_superset_acceptance(kubectl, repository, work, ssh, names):
    digest = import_built_image(repository, ssh, names)
    print('Disposable Superset image imported: ' + LOCAL_IMAGE + ' ' + digest, flush=True)
    with bareplane_postgres(kubectl, repository, work, ssh, names, 'superset-pg') as (postgres, primary):
        command, api = postgres.command, postgres.api
        psql(postgres, primary, 'CREATE DATABASE superset OWNER app')
        psql(postgres, primary, "CREATE TABLE drill (value text NOT NULL); ALTER TABLE drill OWNER TO app; INSERT INTO drill VALUES ('" + SENTINEL + "')",
             database='app')
        user, password = application_credentials(postgres)
        application = api('get', 'secret', 'bareplane-postgres-app', '-n', 'data-postgres', '-o', 'json')['data']
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name='data-trino')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='trino-postgres', namespace='data-trino'), type='Opaque',
                                              data=dict(username=application['username'], password=application['password'])))
        trino = ComponentAcceptance(kubectl, repository, 'trino', profile='superset')
        trino.api('create', '-f', '-', '-o', 'json', data=trino.app)
        trino.wait_application()
        admin = secrets.token_urlsafe(18)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='superset-runtime', namespace=NAMESPACE), type='Opaque',
            stringData={'secret-key': secrets.token_urlsafe(42), 'admin-username': 'bareplane-admin', 'admin-password': admin,
                        'database-uri': 'postgresql+psycopg2://' + urllib.parse.quote(user, safe='') + ':' + urllib.parse.quote(password, safe='')
                        + '@bareplane-postgres-rw.data-postgres.svc:5432/superset'}))
        superset = ComponentAcceptance(kubectl, repository, 'superset')
        rendered = next(obj for obj in yaml.safe_load_all((repository / 'components/superset/resources.yaml').read_bytes()) if obj['kind'] == 'Deployment')
        placeholder = rendered['spec']['template']['spec']['containers'][0]['image'].split('@', 1)[0]
        # Swap the fixture's placeholder for the CI-built image. The runtime
        # does not resolve a locally imported image by digest, so the test uses
        # its imported tag; a real installation pins its pushed build's digest.
        source = copy.deepcopy(superset.app['spec']['source'])
        source['kustomize'] = dict(images=[placeholder.rsplit(':', 1)[0] + '=' + LOCAL_IMAGE])
        superset.app['spec']['source'] = source
        superset.api('create', '-f', '-', '-o', 'json', data=superset.app)
        superset.wait_application()

        def client(name, namespace):
            pod = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='v1', kind='Pod', metadata=dict(name=name, namespace=namespace),
                spec=dict(restartPolicy='Never', automountServiceAccountToken=False,
                          securityContext=dict(runAsNonRoot=True, runAsUser=1000, seccompProfile=dict(type='RuntimeDefault')),
                          tolerations=[dict(key='node-role.kubernetes.io/control-plane', operator='Exists', effect='NoSchedule')],
                          containers=[dict(name='client', image=LOCAL_IMAGE, imagePullPolicy='IfNotPresent',
                                           command=['/app/.venv/bin/python', '-c', CLIENT],
                                           env=[dict(name='ADMIN_USERNAME', value='bareplane-admin'), dict(name='ADMIN_PASSWORD', value=admin)],
                                           securityContext=dict(allowPrivilegeEscalation=False, capabilities=dict(drop=['ALL'])),
                                           resources=dict(requests=dict(cpu='10m', memory='256Mi'), limits=dict(memory='512Mi')))])))

            def finished():
                phase = api('get', 'pod', name, '-n', namespace, '-o', 'json').get('status', {}).get('phase')
                return phase if phase in {'Succeeded', 'Failed'} else None

            phase = wait_for(finished, 'Superset API client did not finish', timeout=600)
            output = command('logs', name, '-n', namespace, '--tail=5').decode(errors='replace').strip().splitlines()
            command('delete', '--raw=/api/v1/namespaces/' + namespace + '/pods/' + name, '-f', '-',
                    data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))
            return phase, (json.loads(output[-1]) if phase == 'Succeeded' and output else output[-3:])

        phase, result = client('api-client', NAMESPACE)
        print('Disposable Superset API summary: ' + json.dumps(result), flush=True)
        if phase != 'Succeeded' or result.get('anonymous') != 401 or result.get('login') != 200 or result.get('database') != 201 \
                or result.get('query') != 200 or SENTINEL not in result.get('rows', []):
            raise RuntimeError('Superset did not authenticate, register Trino and return the Postgres row through it')
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name='superset-outsider',
                                                                                              labels={'pod-security.kubernetes.io/enforce': 'restricted'})))
        phase, _ = client('outsider', 'superset-outsider')
        if phase != 'Failed':
            raise RuntimeError('An unlabelled namespace reached Superset')
        identity = superset.deployment_identity('bareplane-superset')
        superset.refresh()
        if superset.deployment_identity('bareplane-superset') != identity:
            raise RuntimeError('Unchanged reconciliation restarted Superset')
    print('Argo-owned Superset, built from images/superset, migrated its metadata into the Bareplane Postgres, required '
          'authentication, registered Trino and returned a Postgres row through a SQL Lab query, refused an unlabelled namespace '
          'and preserved identity on refresh.', flush=True)
