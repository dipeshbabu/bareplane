import importlib.util
import os
import pathlib
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))

from fake_s3 import FakeS3Server


class FakeS3Test(unittest.TestCase):
    def test_non_loopback_binding_is_restricted_to_disposable_runners(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.dict(os.environ, {'GITHUB_ACTIONS': '', 'BAREPLANE_DISPOSABLE_VM': ''}):
            for address in ['192.0.2.1', '0.0.0.0', '10.0.0.1']:
                with self.assertRaises(ValueError):
                    FakeS3Server(pathlib.Path(directory) / address, address)

    @unittest.skipUnless(importlib.util.find_spec('moto') and importlib.util.find_spec('boto3'), 'moto is installed only for the backup drill')
    def test_private_ca_tls_round_trip(self):
        with tempfile.TemporaryDirectory() as directory:
            with FakeS3Server(pathlib.Path(directory) / 's3', port=0) as server:
                server.url = 'https://127.0.0.1:' + str(server.server.server_port)
                client = server.client()
                client.create_bucket(Bucket='bareplane-ci')
                client.put_object(Bucket='bareplane-ci', Key='lab/sentinel', Body=b'value')
                self.assertEqual(client.get_object(Bucket='bareplane-ci', Key='lab/sentinel')['Body'].read(), b'value')


if __name__ == '__main__':
    unittest.main()
