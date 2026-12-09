"""Strimzi Kafka TLS produce/consume and broker recovery on disposable KVM nodes."""

import json
import time

import yaml

from component_acceptance import ComponentAcceptance

NAMESPACE = 'data-kafka'
CLASS = 'lab-dynamic-csi'
CLUSTER = 'bareplane-kafka'
BROKER = CLUSTER + '-combined-0'
MESSAGES = ['recovery-drill-1', 'recovery-drill-2', 'recovery-drill-3']
# Bounded client timeouts turn a TLS or metadata failure into a failed pod
# with its error, instead of a producer retrying until the drill times out.
CLIENT_CONFIG = ('security.protocol=SSL\\nssl.truststore.type=PEM\\nssl.truststore.location=/certs/ca.crt\\nacks=all\\n'
                 'max.block.ms=60000\\ndelivery.timeout.ms=90000\\nrequest.timeout.ms=30000\\n')


def wait_for(predicate, message, timeout=600):
    deadline = time.monotonic() + timeout
    while True:
        value = predicate()
        if value:
            return value
        if time.monotonic() >= deadline:
            raise RuntimeError(message)
        time.sleep(3)


def run_kafka_acceptance(kubectl, repository, ssh, names):
    component = ComponentAcceptance(kubectl, repository, 'kafka')
    command, api = component.command, component.api
    operator = list(yaml.safe_load_all((repository / 'components/kafka/operator.yaml').read_bytes()))
    deployment = next(obj for obj in operator if obj['kind'] == 'Deployment')
    mappings = next(variable['value'] for variable in deployment['spec']['template']['spec']['containers'][0]['env']
                    if variable['name'] == 'STRIMZI_KAFKA_IMAGES')
    # The operator maps every supported version; clients use the deployed one.
    deployed = next(obj for obj in yaml.safe_load_all((repository / 'components/kafka/cluster.yaml').read_bytes())
                    if obj['kind'] == 'Kafka')['spec']['kafka']['version']
    image = dict(line.strip().split('=', 1) for line in mappings.splitlines() if line.strip())[deployed]

    # Test-only stand-in for an operator-managed class: pre-created local
    # volumes. It proves the Kafka retention contract, not a storage backend.
    command('create', '-f', '-', data=dict(apiVersion='storage.k8s.io/v1', kind='StorageClass', metadata=dict(name=CLASS),
                                          provisioner='kubernetes.io/no-provisioner', reclaimPolicy='Retain',
                                          volumeBindingMode='WaitForFirstConsumer'))
    for index, node in enumerate((names * 2)[:2]):
        directory = '/var/lib/bareplane-ci-volumes/kafka' + str(index)
        ssh(node, 'install -d -m 0700 ' + directory)
        command('create', '-f', '-', data=dict(apiVersion='v1', kind='PersistentVolume', metadata=dict(name='ci-kafka-' + str(index)),
            spec=dict(capacity=dict(storage='2Gi'), volumeMode='Filesystem', accessModes=['ReadWriteOnce'],
                      persistentVolumeReclaimPolicy='Retain', storageClassName=CLASS, local=dict(path=directory),
                      nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
                          dict(key='kubernetes.io/hostname', operator='In', values=[node])])])))))
    component.install()
    kafka = api('get', 'kafka.kafka.strimzi.io', CLUSTER, '-n', NAMESPACE, '-o', 'json')
    command('create', '-f', '-', data=dict(apiVersion='kafka.strimzi.io/v1', kind='KafkaTopic',
        metadata=dict(name='recovery-drill', namespace=NAMESPACE, labels={'strimzi.io/cluster': CLUSTER}),
        spec=dict(partitions=1, replicas=1)))

    def topic_ready():
        status = api('get', 'kafkatopic.kafka.strimzi.io', 'recovery-drill', '-n', NAMESPACE, '-o', 'json').get('status', {})
        return any(condition.get('type') == 'Ready' and condition.get('status') == 'True' for condition in status.get('conditions', []))

    wait_for(topic_ready, 'Declarative KafkaTopic did not become ready')

    def client(name, script):
        # A short-lived client trusting only the Strimzi cluster CA.
        pod = api('create', '-f', '-', '-o', 'json', data=dict(apiVersion='v1', kind='Pod', metadata=dict(name=name, namespace=NAMESPACE),
            spec=dict(restartPolicy='Never', automountServiceAccountToken=False,
                      securityContext=dict(runAsNonRoot=True, seccompProfile=dict(type='RuntimeDefault')),
                      tolerations=[dict(key='node-role.kubernetes.io/control-plane', operator='Exists', effect='NoSchedule')],
                      volumes=[dict(name='certs', secret=dict(secretName=CLUSTER + '-cluster-ca-cert', items=[dict(key='ca.crt', path='ca.crt')])),
                               dict(name='tmp', emptyDir={})],
                      containers=[dict(name='client', image=image, command=['/bin/sh', '-c', "printf '" + CLIENT_CONFIG + "' > /tmp/client.properties && " + script],
                                       volumeMounts=[dict(name='certs', mountPath='/certs', readOnly=True), dict(name='tmp', mountPath='/tmp')],
                                       env=[dict(name='LOG_DIR', value='/tmp/logs')],
                                       securityContext=dict(allowPrivilegeEscalation=False, capabilities=dict(drop=['ALL'])),
                                       resources=dict(requests=dict(cpu='50m', memory='256Mi'), limits=dict(memory='512Mi')))])))

        def finished():
            phase = api('get', 'pod', name, '-n', NAMESPACE, '-o', 'json').get('status', {}).get('phase')
            return phase if phase in {'Succeeded', 'Failed'} else None

        try:
            phase = wait_for(finished, 'Kafka client ' + name + ' did not finish', timeout=300)
        except RuntimeError:
            # Public fixture state only: phase, container reasons and the
            # client's own tool output (topic names and drill messages).
            current = api('get', 'pod', name, '-n', NAMESPACE, '-o', 'json').get('status', {})
            print('Disposable Kafka client status: ' + json.dumps(dict(phase=current.get('phase'), conditions=[
                {key: condition.get(key) for key in ['type', 'status', 'reason']} for condition in current.get('conditions', [])],
                containers=[dict(ready=status.get('ready'), state=status.get('state')) for status in current.get('containerStatuses', [])])), flush=True)
            try:
                print('Disposable Kafka client output: ' + command('logs', name, '-n', NAMESPACE, '--tail=40').decode(errors='replace')[-3000:], flush=True)
            except RuntimeError:
                pass
            raise
        output = command('logs', name, '-n', NAMESPACE, '--tail=50').decode(errors='replace')
        command('delete', '--raw=/api/v1/namespaces/' + NAMESPACE + '/pods/' + name, '-f', '-',
                data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))
        if phase != 'Succeeded':
            # Only public fixture topic names and client tool messages.
            print('Disposable Kafka client output: ' + output[-2000:], flush=True)
            raise RuntimeError('Kafka client ' + name + ' failed')
        return output

    bootstrap = CLUSTER + '-kafka-bootstrap:9093'
    client('producer', "printf '" + '\\n'.join(MESSAGES) + "\\n' | /opt/kafka/bin/kafka-console-producer.sh --bootstrap-server " + bootstrap
           + ' --command-config /tmp/client.properties --topic recovery-drill')

    def consume(name):
        output = client(name, '/opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server ' + bootstrap
                        + ' --command-config /tmp/client.properties --topic recovery-drill --from-beginning --max-messages 3 --timeout-ms 120000')
        if [line for line in output.splitlines() if line.startswith('recovery-drill-')] != MESSAGES:
            print('Disposable Kafka consumer output: ' + output[-2000:], flush=True)
            raise RuntimeError('Consumed messages do not match the acknowledged writes')

    consume('consumer-before')
    claim = api('get', 'pvc', 'data-0-' + BROKER, '-n', NAMESPACE, '-o', 'json')
    pod = api('get', 'pod', BROKER, '-n', NAMESPACE, '-o', 'json')
    command('delete', '--raw=/api/v1/namespaces/' + NAMESPACE + '/pods/' + BROKER, '-f', '-',
            data=dict(apiVersion='v1', kind='DeleteOptions', preconditions=dict(uid=pod['metadata']['uid'])))

    def replaced():
        current = api('get', 'pod', BROKER, '-n', NAMESPACE, '--ignore-not-found', '-o', 'json')
        return current and current['metadata']['uid'] != pod['metadata']['uid'] and any(
            condition.get('type') == 'Ready' and condition.get('status') == 'True' for condition in current.get('status', {}).get('conditions', []))

    wait_for(replaced, 'Deleted Kafka broker was not replaced and ready')
    wait_for(lambda: any(condition.get('type') == 'Ready' and condition.get('status') == 'True' for condition in
                         api('get', 'kafka.kafka.strimzi.io', CLUSTER, '-n', NAMESPACE, '-o', 'json').get('status', {}).get('conditions', [])),
             'Kafka did not report Ready after broker recovery')
    if api('get', 'pvc', 'data-0-' + BROKER, '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != claim['metadata']['uid']:
        raise RuntimeError('Broker recovery replaced its retained claim')
    consume('consumer-after')
    component.refresh()
    if api('get', 'kafka.kafka.strimzi.io', CLUSTER, '-n', NAMESPACE, '-o', 'json')['metadata']['uid'] != kafka['metadata']['uid']:
        raise RuntimeError('Unchanged reconciliation replaced the owned Kafka cluster')
    print('Argo-owned Strimzi Kafka passed KRaft readiness, a declarative topic, TLS acks=all writes, broker pod replacement '
          'on its retained claim with every acknowledged message consumed again, and identity-preserving refresh.', flush=True)
