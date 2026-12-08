"""Disposable TLS S3-compatible endpoint (moto) for backup/restore drills."""

import ipaddress
import os
import ssl
import threading
from datetime import datetime, timedelta, timezone

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

from fake_vault import certificate_authority


class FakeS3Server:
    """moto's S3 backend behind a private-CA TLS listener.

    Non-loopback binding is restricted to the disposable GitHub VM bridge so a
    developer machine never exposes an unauthenticated object store.
    """

    def __init__(self, directory, address='127.0.0.1', port=9443):
        if address != '127.0.0.1' and (address != '192.0.2.1' or os.environ.get('GITHUB_ACTIONS') != 'true'
                                      or os.environ.get('BAREPLANE_DISPOSABLE_VM') != '1'):
            raise ValueError('Non-loopback fake S3 is restricted to the disposable GitHub VM bridge')
        directory.mkdir(mode=0o700)
        ca_key, ca = certificate_authority()
        leaf_key = ec.generate_private_key(ec.SECP256R1())
        now = datetime.now(timezone.utc)
        leaf = x509.CertificateBuilder().subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, 'Disposable S3')])) \
            .issuer_name(ca.subject).public_key(leaf_key.public_key()).serial_number(x509.random_serial_number()) \
            .not_valid_before(now - timedelta(minutes=5)).not_valid_after(now + timedelta(days=1)) \
            .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True) \
            .add_extension(x509.KeyUsage(True, False, False, False, False, False, False, False, False), critical=True) \
            .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), critical=False) \
            .add_extension(x509.AuthorityKeyIdentifier.from_issuer_public_key(ca_key.public_key()), critical=False) \
            .add_extension(x509.SubjectKeyIdentifier.from_public_key(leaf_key.public_key()), critical=False) \
            .add_extension(x509.SubjectAlternativeName([x509.IPAddress(ipaddress.ip_address(address))]), critical=False) \
            .sign(ca_key, hashes.SHA256())
        self.ca = ca.public_bytes(serialization.Encoding.PEM)
        self.ca_file = directory / 'ca.crt'
        self.ca_file.write_bytes(self.ca)
        certificate, key = directory / 'server.crt', directory / 'server.key'
        certificate.write_bytes(leaf.public_bytes(serialization.Encoding.PEM))
        descriptor = os.open(key, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        with os.fdopen(descriptor, 'wb') as stream:
            stream.write(leaf_key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.minimum_version = ssl.TLSVersion.TLSv1_2
        context.load_cert_chain(certificate, key)
        # Imported lazily: moto is installed only for the backup drill job.
        from moto.moto_server.werkzeug_app import DomainDispatcherApplication, create_backend_app
        from werkzeug.serving import make_server
        self.server = make_server(address, port, DomainDispatcherApplication(create_backend_app), threaded=True, ssl_context=context)
        self.url = 'https://' + address + ':' + str(port)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *args):
        self.server.shutdown()
        self.thread.join(timeout=10)

    def client(self):
        import boto3
        return boto3.client('s3', endpoint_url=self.url, region_name='us-east-1', verify=str(self.ca_file),
                            aws_access_key_id='disposable', aws_secret_access_key='disposable')
