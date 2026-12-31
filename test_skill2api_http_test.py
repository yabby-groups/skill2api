"""Regression tests for the Skill2API HTTP smoke-test client."""

from __future__ import annotations

import importlib.util
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import test_skill2api_http as client


class DirectTaskTests(unittest.TestCase):
    """Check direct file transfers and event resumption."""

    def setUp(self) -> None:
        self.auth = Mock(endpoint="http://192.0.2.1:18080")
        self.auth.authorization.return_value = "Skill2API-Key encrypted"
        self.task = client.DirectTask(self.auth, request_id="assigned")

    def test_upload_and_download(self) -> None:
        files = [{"path": "inputs/video.mp4"}, {"path": "outputs/movie.mp4", "size": 6, "modified_at": "now"}]
        responses = [io.BytesIO(json.dumps({"data": {"request_id": self.task.request_id}}).encode()), io.BytesIO(b'{"data":{}}'),
                     io.BytesIO(json.dumps({"data": files}).encode()), io.BytesIO(b"result")]
        with tempfile.TemporaryDirectory() as tmp, patch.object(client.OPENER, "open", side_effect=responses) as worker:
            path = Path(tmp) / "input"
            path.write_bytes(b"local-content")
            self.task.api(create=True, prompt="private")
            self.task.upload(path, "test.bin")
            self.assertIn(b"local-content", b"".join(worker.call_args.args[0].data))
            self.task.download_video(Path(tmp))
            self.assertEqual((Path(tmp) / "movie.mp4").read_bytes(), b"result")
            for call in worker.call_args_list:
                request = call.args[0]
                self.assertTrue(request.full_url.startswith(self.auth.endpoint + "/v1/tasks"))
                self.assertEqual(request.get_header("Authorization"), "Skill2API-Key encrypted")

    def test_event_reconnect(self) -> None:
        states = [{"status": "running"}, {"status": "running"}, {"status": "succeeded"}]
        streams = [io.BytesIO(b'data: {"type":"running","data":{},"id":4}\n\n'),
                   io.BytesIO(b'data: {"type":"succeeded","data":{},"id":5}\n\n')]
        with patch.object(self.task, "api", side_effect=states), patch.object(self.task, "open", side_effect=streams) as events:
            self.assertEqual("succeeded", self.task.wait(10, 1)["status"])
            self.assertEqual("4", events.call_args.kwargs["headers"]["Last-Event-ID"])


@unittest.skipUnless(importlib.util.find_spec("cryptography"), "requires cryptography")
class EncryptedKeyTests(unittest.TestCase):
    """Discover the worker and its key in one request to Myna."""

    def test_direct_create_and_delete(self) -> None:
        """Send no OAuth request, raw key or client-selected task ID."""
        from cryptography.hazmat.primitives import serialization
        from cryptography.hazmat.primitives.asymmetric import rsa

        private = rsa.generate_private_key(public_exponent=65537, key_size=3072)
        public = private.public_key().public_bytes(
            serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo).decode()
        worker = "http://192.0.2.1:18080"
        record = {"worker": worker, "public_key": public}
        responses = [
            io.BytesIO(json.dumps(record).encode()),
            io.BytesIO(b'{"data":{"request_id":"assigned"}}'),
            io.BytesIO(b'{"data":{"status":"deleted"}}'),
        ]
        with patch.object(client.OPENER, "open", side_effect=responses) as transport:
            task = client.DirectTask(client.WorkerKey("model-test-key"))
            task.api(create=True, skill_name="demo", prompt="test")
            task.delete()
        lookup, create, delete = [c.args[0] for c in transport.call_args_list]
        self.assertEqual(lookup, "https://huabot.com/api/skill2api/public-key/")
        self.assertEqual(worker + "/v1/tasks", create.full_url)
        self.assertNotIn("request_id", json.loads(create.data))
        self.assertEqual("DELETE", delete.get_method())
        self.assertEqual(worker + "/v1/tasks/assigned", delete.full_url)
        for req in (create, delete):
            self.assertTrue(req.get_header("Authorization").startswith("Skill2API-Key "))
            self.assertNotIn("model-test-key", str(req.header_items()))
        self.assertNotEqual(create.get_header("Authorization"), delete.get_header("Authorization"))

    def test_untrusted_key_source(self) -> None:
        """Reject plaintext Myna access and invalid worker addresses before contacting the worker."""
        with patch.object(client.OPENER, "open", return_value=io.BytesIO(b'{"worker":"other"}')) as transport:
            with self.assertRaises(ValueError):
                client.WorkerKey("test", "http://myna.test")
            transport.assert_not_called()
            with self.assertRaisesRegex(ValueError, "Invalid worker"):
                client.WorkerKey("test")
            transport.assert_called_once()


if __name__ == "__main__":
    unittest.main()
