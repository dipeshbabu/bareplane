"""Flink checkpoints, savepoints and resume-from-savepoint on a disposable VM."""

import base64
import json
import time

import yaml

from component_acceptance import ComponentAcceptance
from fake_s3 import FakeS3Server

NAMESPACE = 'data-flink'
JOB = 'bareplane-flink-drill'


def wait_for(predicate, message, timeout=900):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(5)


def run_flink_acceptance(kubectl, repository, work):
    component = ComponentAcceptance(kubectl, repository, 'flink')
    command, api = component.command, component.api
    operator = (repository / 'components/flink/operator.yaml').read_text()
    state = operator.split('state.checkpoints.dir: s3://', 1)[1].split('\n', 1)[0].rsplit('/checkpoints', 1)[0]
    bucket, prefix = state.split('/', 1)
    with FakeS3Server(work / 'fake-s3-flink', '192.0.2.1') as server:
        objects = server.client()
        objects.create_bucket(Bucket=bucket)
        # Documented pre-handoff Secrets; values stay in the disposable cluster.
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Namespace', metadata=dict(name=NAMESPACE)))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='flink-checkpoints-s3', namespace=NAMESPACE), type='Opaque',
                                              stringData=dict(ACCESS_KEY_ID='disposable', ACCESS_SECRET_KEY='disposable')))
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='Secret', metadata=dict(name='flink-checkpoints-ca', namespace=NAMESPACE), type='Opaque',
                                              data={'ca.crt': base64.b64encode(server.ca).decode()}))
        component.api('create', '-f', '-', '-o', 'json', data=component.app)
        component.wait_application()
        command('create', '-f', '-', data=yaml.safe_load((repository / 'examples/flink-checkpointed-job.yaml').read_bytes()))

        def deployment():
            return api('get', 'flinkdeployment.flink.apache.org', JOB, '-n', NAMESPACE, '-o', 'json')

        def diagnostics():
            status = deployment().get('status', {})
            # Public fixture state only: lifecycle, job state and error class text.
            print('Disposable Flink status: ' + json.dumps(dict(lifecycle=status.get('lifecycleState'), job=status.get('jobStatus', {}).get('state'),
                  jm=status.get('jobManagerDeploymentStatus'), error=(status.get('error') or '')[:600])), flush=True)
            for pod in api('get', 'pods', '-n', NAMESPACE, '-o', 'json')['items'][:6]:
                print('Disposable Flink pod: ' + json.dumps(dict(name=pod['metadata']['name'], phase=pod.get('status', {}).get('phase'),
                      waiting=[s.get('state', {}).get('waiting', {}).get('reason') for s in pod.get('status', {}).get('containerStatuses', [])])), flush=True)
            try:
                # Operator and JobManager lines about snapshots carry Flink's
                # exception text and S3 paths, never the injected credentials.
                for target in ['deployment/flink-kubernetes-operator', 'deployment/' + JOB]:
                    log = command('logs', target, '-n', NAMESPACE, '--tail=2000', timeout=60).decode(errors='replace').splitlines()
                    lines = [line[:400] for line in log if any(word in line.lower() for word in ['savepoint', 'snapshot', 'exception', 'caused by'])]
                    print('Disposable Flink ' + target + ' snapshot lines:\n' + '\n'.join(lines[-25:]), flush=True)
            except RuntimeError:
                pass

        def running():
            status = deployment().get('status', {})
            if status.get('jobStatus', {}).get('state') == 'FAILED':
                raise RuntimeError('The Flink drill job failed')
            return status.get('lifecycleState') == 'STABLE' and status.get('jobStatus', {}).get('state') == 'RUNNING'

        def listed(part):
            return [item['Key'] for item in objects.list_objects_v2(Bucket=bucket, Prefix=prefix + '/' + part + '/').get('Contents', [])]

        try:
            wait_for(running, 'The Flink drill job did not start running')
            wait_for(lambda: any(key.endswith('_metadata') for key in listed('checkpoints')),
                     'No completed checkpoint reached the off-host bucket')
            snapshot = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='flink.apache.org/v1beta1', kind='FlinkStateSnapshot',
                metadata=dict(name='drill-savepoint', namespace=NAMESPACE),
                spec=dict(backoffLimit=1, jobReference=dict(kind='FlinkDeployment', name=JOB),
                          savepoint=dict(alreadyExists=False, disposeOnDelete=False, formatType='NATIVE'))))

            def snapshot_path():
                status = api('get', 'flinkstatesnapshot.flink.apache.org', 'drill-savepoint', '-n', NAMESPACE, '-o', 'json').get('status', {})
                if status.get('state') == 'FAILED':
                    # Flink exception text only; the snapshot holds no credentials.
                    print('Disposable Flink savepoint error: ' + str(status.get('error'))[:1500], flush=True)
                    raise RuntimeError('The requested Flink savepoint failed')
                return status.get('path') if status.get('state') == 'COMPLETED' else None

            savepoint = wait_for(snapshot_path, 'The requested Flink savepoint did not complete', timeout=600)
            if not savepoint.startswith('s3://' + state + '/savepoints/') or \
                    not any(key.endswith('_metadata') for key in listed('savepoints')):
                raise RuntimeError('The savepoint was not written to the off-host bucket')
            first_job = deployment()['status']['jobStatus']['jobId']
            jobmanager = api('get', 'pods', '-n', NAMESPACE, '-l', 'component=jobmanager', '-o', 'json')['items']
            # Suspending stops the job onto a final savepoint. The operator may
            # keep the finished JobManager briefly, so assert the savepoint and
            # the restore rather than pod deletion timing.
            api('patch', 'flinkdeployment.flink.apache.org', JOB, '-n', NAMESPACE, '--type=merge', '-p', json.dumps({'spec': {'job': {'state': 'suspended'}}}), '-o', 'json')
            wait_for(lambda: deployment().get('status', {}).get('lifecycleState') == 'SUSPENDED', 'Suspending did not stop the job')
            resume_from = wait_for(lambda: deployment()['status']['jobStatus'].get('upgradeSavepointPath'),
                                   'Suspending did not record a savepoint to resume from', timeout=300)
            if not resume_from.startswith('s3://' + state + '/savepoints/'):
                raise RuntimeError('Suspending did not record an off-host savepoint to resume from')
            api('patch', 'flinkdeployment.flink.apache.org', JOB, '-n', NAMESPACE, '--type=merge', '-p', json.dumps({'spec': {'job': {'state': 'running'}}}), '-o', 'json')
            wait_for(lambda: running() and deployment()['status']['jobStatus'].get('jobId') not in ('', None, first_job),
                     'The Flink drill job did not resume as a new job')

            def restored():
                pods = [pod for pod in api('get', 'pods', '-n', NAMESPACE, '-l', 'component=jobmanager', '-o', 'json')['items']
                        if pod['metadata']['uid'] not in {old['metadata']['uid'] for old in jobmanager}
                        and pod.get('status', {}).get('phase') == 'Running']
                for pod in sorted(pods, key=lambda item: item['metadata']['creationTimestamp'], reverse=True):
                    log = command('logs', pod['metadata']['name'], '-n', NAMESPACE, '-c', 'flink-main-container', '--tail=5000').decode(errors='replace')
                    if resume_from in log:
                        return pod['metadata']['name']
                return None

            wait_for(restored, 'No new JobManager restored the job from its savepoint', timeout=300)
        except RuntimeError:
            diagnostics()
            raise
        command('delete', '--raw=/apis/flink.apache.org/v1beta1/namespaces/' + NAMESPACE + '/flinkstatesnapshots/drill-savepoint', '-f', '-',
                data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=snapshot['metadata']['uid'])))
        identity = component.deployment_identity('flink-kubernetes-operator')
        component.refresh()
        if component.deployment_identity('flink-kubernetes-operator') != identity:
            raise RuntimeError('Unchanged reconciliation restarted the Flink operator')
    print('Argo-owned Flink operator ran the documented job with checkpoints in the TLS object store, completed a requested '
          'savepoint there, suspended the job onto a final savepoint, and resumed it on a new JobManager from that savepoint '
          '(previous job ' + first_job + ').', flush=True)
