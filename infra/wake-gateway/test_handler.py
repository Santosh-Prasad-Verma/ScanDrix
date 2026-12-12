import hashlib
import hmac
import importlib
import json
import os
import sys
import types
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

MODULE_DIR = str(Path(__file__).resolve().parent)
if MODULE_DIR not in sys.path:
    sys.path.insert(0, MODULE_DIR)


def _install_fake_boto3():
    fake_sqs = MagicMock()
    fake_ec2 = MagicMock()

    boto3_mod = types.ModuleType("boto3")

    def _client(service_name, config=None):
        if service_name == "sqs":
            return fake_sqs
        if service_name == "ec2":
            return fake_ec2
        raise ValueError(f"unexpected boto3 client: {service_name}")

    boto3_mod.client = _client

    botocore_mod = types.ModuleType("botocore")
    botocore_config_mod = types.ModuleType("botocore.config")

    class _Config:
        def __init__(self, **kwargs):
            self.kwargs = kwargs

    botocore_config_mod.Config = _Config

    botocore_exc_mod = types.ModuleType("botocore.exceptions")

    class _ClientError(Exception):
        def __init__(self, error_response=None, operation_name="op"):
            super().__init__(operation_name)
            self.response = error_response or {}

    botocore_exc_mod.ClientError = _ClientError
    return (
        {
            "boto3": boto3_mod,
            "botocore": botocore_mod,
            "botocore.config": botocore_config_mod,
            "botocore.exceptions": botocore_exc_mod,
        },
        fake_sqs,
        fake_ec2,
    )


def _load_handler(env_overrides):
    fake_mods, fake_sqs, fake_ec2 = _install_fake_boto3()
    clean_env = {
        k: v
        for k, v in os.environ.items()
        if k
        not in {
            "GITHUB_WEBHOOK_SECRET",
            "BACKEND_EC2_INSTANCE_ID",
            "EC2_INSTANCE_ID",
            "SQS_FIFO_QUEUE_URL",
            "AWS_REGION",
        }
    }
    clean_env.update(env_overrides)
    with patch.dict(os.environ, clean_env, clear=True):
        with patch.dict(sys.modules, fake_mods):
            if "handler" in sys.modules:
                mod = importlib.reload(sys.modules["handler"])
            else:
                mod = importlib.import_module("handler")
    return mod, fake_sqs, fake_ec2


def _sign(secret: str, raw: bytes) -> str:
    digest = hmac.new(secret.encode("utf-8"), msg=raw, digestmod=hashlib.sha256).hexdigest()
    return f"sha256={digest}"


class WakeGatewaySecurityTest(unittest.TestCase):
    def test_empty_webhook_secret_fails_closed_with_401(self):
        mod, fake_sqs, fake_ec2 = _load_handler({})
        body = json.dumps({"repository": {"id": 1, "full_name": "acme/app"}})
        event = {
            "headers": {
                "X-GitHub-Event": "pull_request",
                "X-GitHub-Delivery": "deliv-1",
                "X-Hub-Signature-256": _sign("", body.encode("utf-8")),
            },
            "body": body,
            "isBase64Encoded": False,
        }
        resp = mod.handler(event, None)
        self.assertEqual(resp["statusCode"], 401)
        fake_sqs.send_message.assert_not_called()
        fake_ec2.start_instances.assert_not_called()

    def test_no_hardcoded_ec2_instance_id_fallback(self):
        mod, _, fake_ec2 = _load_handler({"GITHUB_WEBHOOK_SECRET": "top-secret"})
        self.assertEqual(mod.EC2_INSTANCE_ID, "")
        mod._last_ec2_wake_ts = 0.0
        mod.wake_backend_ec2_if_needed()
        fake_ec2.start_instances.assert_not_called()

    def test_invalid_signature_returns_401(self):
        mod, fake_sqs, fake_ec2 = _load_handler({"GITHUB_WEBHOOK_SECRET": "top-secret"})
        event = {
            "headers": {
                "X-GitHub-Event": "ping",
                "X-Hub-Signature-256": "sha256=deadbeef",
            },
            "body": "{}",
        }
        resp = mod.handler(event, None)
        self.assertEqual(resp["statusCode"], 401)
        fake_sqs.send_message.assert_not_called()
        fake_ec2.start_instances.assert_not_called()

    def test_valid_signed_webhook_enqueues_sqs_and_wakes_configured_ec2(self):
        secret = "lambda-webhook-secret"
        instance_id = "i-0123456789abcdef0"
        queue_url = "https://sqs.us-east-1.amazonaws.com/123456789012/scandrix.fifo"
        mod, fake_sqs, fake_ec2 = _load_handler(
            {
                "GITHUB_WEBHOOK_SECRET": secret,
                "BACKEND_EC2_INSTANCE_ID": instance_id,
                "SQS_FIFO_QUEUE_URL": queue_url,
            }
        )
        body = json.dumps(
            {
                "number": 12,
                "repository": {"id": 55, "full_name": "acme/repo"},
                "installation": {"id": 88},
            }
        )
        event = {
            "headers": {
                "X-GitHub-Event": "pull_request",
                "X-GitHub-Delivery": "deliv-valid-1",
                "X-Hub-Signature-256": _sign(secret, body.encode("utf-8")),
            },
            "body": body,
            "isBase64Encoded": False,
        }
        resp = mod.handler(event, None)
        self.assertEqual(resp["statusCode"], 202)
        fake_sqs.send_message.assert_called_once()
        fake_ec2.start_instances.assert_called_once_with(InstanceIds=[instance_id])

    def test_lambda_handler_entrypoint_exposed(self):
        mod, _, _ = _load_handler({"GITHUB_WEBHOOK_SECRET": "top-secret"})
        self.assertTrue(callable(getattr(mod, "lambda_handler", None)))


if __name__ == "__main__":
    unittest.main()
