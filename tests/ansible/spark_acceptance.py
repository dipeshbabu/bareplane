"""Native Spark-on-Kubernetes SparkPi submission on disposable KVM nodes."""

import re
import time

import yaml

from component_acceptance import ComponentAcceptance

NAMESPACE = 'data-spark'


def wait_for(predicate, message, timeout=900):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def run_spark_acceptance(kubectl, repository):
    component = ComponentAcceptance(kubectl, repository, 'spark')
    command, api = component.command, component.api
    component.install()
    namespace = api('get', 'namespace', NAMESPACE, '-o', 'json')
    if namespace['metadata'].get('labels', {}).get('pod-security.kubernetes.io/enforce') != 'restricted':
        raise RuntimeError('Spark namespace is not restricted')
    job = yaml.safe_load((repository / 'examples/spark-pi-job.yaml').read_bytes())
    created = api('create', '-f', '-', '-o', 'json', data=job)
    seen_executors = set()

    def finished():
        for pod in api('get', 'pods', '-n', NAMESPACE, '-l', 'spark-role=executor', '-o', 'json')['items']:
            seen_executors.add(pod['metadata']['name'])
        status = api('get', 'job', 'spark-pi', '-n', NAMESPACE, '-o', 'json').get('status', {})
        if status.get('failed'):
            return 'failed'
        return 'succeeded' if status.get('succeeded') == 1 else None

    result = wait_for(finished, 'SparkPi submission did not finish')
    drivers = api('get', 'pods', '-n', NAMESPACE, '-l', 'spark-role=driver', '-o', 'json')['items']
    if len(drivers) != 1:
        # Public example output only: the submitter's Spark tool messages and
        # the Job's condition reasons; no Secrets exist in this namespace.
        status = api('get', 'job', 'spark-pi', '-n', NAMESPACE, '-o', 'json').get('status', {})
        print('Disposable SparkPi Job conditions: ' + str([(item.get('type'), item.get('reason')) for item in status.get('conditions', [])]), flush=True)
        for pod in api('get', 'pods', '-n', NAMESPACE, '-l', 'job-name=spark-pi', '-o', 'json')['items'][:2]:
            log = command('logs', pod['metadata']['name'], '-n', NAMESPACE, '--tail=2000').decode(errors='replace').splitlines()
            # Exception headlines carry the API status and reason; stack frames do not.
            causes = [line[:600] for line in log if not line.startswith('\tat ') and
                      ('Exception' in line or 'Caused by' in line or 'Message:' in line or 'ERROR' in line or 'Failure' in line)]
            print('Disposable SparkPi submitter errors: ' + '\n'.join(causes[:12]), flush=True)
        events = api('get', 'events', '-n', NAMESPACE, '-o', 'json').get('items', [])
        print('Disposable Spark namespace event reasons: ' + str(sorted({(item.get('reason'), item.get('involvedObject', {}).get('kind'))
                                                                         for item in events})), flush=True)
        print('Disposable Spark failure events: ' + str([(item.get('reason'), item.get('involvedObject', {}).get('name'), (item.get('message') or '')[:300])
                                                        for item in events if (item.get('reason') or '').startswith('Failed')][:6]), flush=True)
        raise RuntimeError('Expected exactly one SparkPi driver pod')
    driver = drivers[0]
    log = command('logs', driver['metadata']['name'], '-n', NAMESPACE, '--tail=400').decode(errors='replace')
    if result != 'succeeded' or driver['status'].get('phase') != 'Succeeded':
        # Public example output only: Spark progress and error class names.
        print('Disposable SparkPi driver tail: ' + log[-3000:], flush=True)
        raise RuntimeError('SparkPi application failed')
    estimate = re.search(r'Pi is roughly (3\.1[0-9]+)', log)
    if not estimate:
        raise RuntimeError('SparkPi driver did not report its estimate')
    if not seen_executors and 'executor' not in log.lower():
        raise RuntimeError('SparkPi ran without a Kubernetes executor')
    if driver['spec'].get('serviceAccountName') != 'spark-driver' or driver['spec']['securityContext'].get('runAsNonRoot') is not True:
        raise RuntimeError('Driver did not use the least-privilege identity and restricted template')
    if api('get', 'pods', '-n', NAMESPACE, '-l', 'spark-role=executor', '-o', 'json')['items']:
        raise RuntimeError('Finished application left executor pods behind')
    quota = api('get', 'resourcequota', 'spark-applications', '-n', NAMESPACE, '-o', 'json')
    if 'requests.cpu' not in quota.get('status', {}).get('used', {}):
        raise RuntimeError('Spark namespace quota is not accounting application pods')
    command('delete', '--raw=/apis/batch/v1/namespaces/' + NAMESPACE + '/jobs/spark-pi?propagationPolicy=Background', '-f', '-',
            data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=created['metadata']['uid'])))
    print('Argo-owned Spark namespace ran the documented SparkPi in cluster mode (estimate ' + estimate.group(1) + ') with '
          + str(len(seen_executors)) + ' executor pod(s) under restricted Pod Security, least-privilege identities and quota, '
          'and cleaned up its executors.', flush=True)
