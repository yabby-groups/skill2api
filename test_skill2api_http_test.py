"""Regression tests for the Skill2API HTTP smoke-test client."""

from __future__ import annotations

import io
import json
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import test_skill2api_http as client


class OAuthRefreshTests(unittest.TestCase):
    """Validate persisted OAuth refresh and retry behavior."""

    def make_auth(self, token_file: Path, *, expires_at: float | None) -> client.AuthenticatedClient:
        return client.AuthenticatedClient(
            token_file,
            "https://example.test",
            "client-1",
            client.OAuthToken(
                access_token="old-access",
                refresh_token="old-refresh",
                expires_at=expires_at,
                revoke_endpoint=None,
                token_endpoint="https://example.test/oauth/token",
            ),
        )

    def test_refreshes_before_access_token_expiry_and_persists_rotation(self) -> None:
        """Refresh expiring credentials before issuing the protected request."""
        with tempfile.TemporaryDirectory() as directory:
            token_file = Path(directory) / "token.json"
            auth = self.make_auth(token_file, expires_at=time.time() + 30)
            responses = iter([
                {"access_token": "new-access", "refresh_token": "new-refresh", "expires_in": 3600},
                {"status": "ok"},
            ])
            with patch.object(client, "request_json", side_effect=responses) as request_json:
                self.assertEqual({"status": "ok"}, auth.request_json("https://example.test/protected"))
            saved = json.loads(token_file.read_text(encoding="utf-8"))

        refresh_body = request_json.call_args_list[0].kwargs["body"].decode()
        self.assertIn("grant_type=refresh_token", refresh_body)
        self.assertIn("refresh_token=old-refresh", refresh_body)
        self.assertEqual("Bearer new-access", request_json.call_args_list[1].kwargs["headers"]["Authorization"])
        self.assertEqual("new-refresh", saved["refresh_token"])

    def test_retries_once_after_unauthorized_response(self) -> None:
        """Refresh an otherwise unexpired token once when the API rejects it."""
        with tempfile.TemporaryDirectory() as directory:
            auth = self.make_auth(Path(directory) / "token.json", expires_at=time.time() + 3600)
            responses = iter([
                client.HTTPError(401, "https://example.test/protected", "expired"),
                {"access_token": "new-access", "refresh_token": "new-refresh", "expires_in": 3600},
                {"status": "ok"},
            ])
            with patch.object(client, "request_json", side_effect=responses) as request_json:
                self.assertEqual({"status": "ok"}, auth.request_json("https://example.test/protected"))

        self.assertEqual(3, request_json.call_count)
        self.assertEqual("Bearer old-access", request_json.call_args_list[0].kwargs["headers"]["Authorization"])
        self.assertEqual("Bearer new-access", request_json.call_args_list[2].kwargs["headers"]["Authorization"])


class DirectTaskTests(unittest.TestCase):
    """Check transport separation, streaming and node affinity."""

    def setUp(self) -> None:
        self.auth = Mock(base_url="https://myna.test")
        self.grant = dict(request_id="http-" + "1" * 32, endpoint="https://node.test",
                          access_token="worker-grant", node_id="node", expires_in=900)
        self.auth.request_json.return_value = self.grant
        self.task = client.DirectTask(self.auth, skill_name="demo", model="small")

    def test_upload_and_download_never_reach_myna(self) -> None:
        """Only allocation metadata may be sent to the control plane."""
        files = [{"path": "inputs/video.mp4"}, {"path": "outputs/movie.mp4", "size": 6, "modified_at": "now"}]
        responses = [io.BytesIO(b'{"data":{}}'), io.BytesIO(b'{"data":{}}'),
                     io.BytesIO(json.dumps({"data": files}).encode()), io.BytesIO(b"result")]
        with tempfile.TemporaryDirectory() as tmp, patch.object(client.OPENER, "open", side_effect=responses) as worker:
            path = Path(tmp) / "input"
            path.write_bytes(b"local-content")
            self.task.api(create=True, request_id=self.task.request_id, prompt="private")
            self.task.upload(path, "test.bin")
            self.assertIn(b"local-content", b"".join(worker.call_args.args[0].data))
            self.task.download_video(Path(tmp))
            self.assertEqual((Path(tmp) / "movie.mp4").read_bytes(), b"result")
            for call in worker.call_args_list:
                request = call.args[0]
                self.assertTrue(request.full_url.startswith("https://node.test/v1/tasks"))
                self.assertEqual(request.headers["Authorization"], "Bearer worker-grant")
        self.auth.request_json.assert_called_once()
        call = self.auth.request_json.call_args
        self.assertEqual("https://myna.test/api/skill2api/allocate/", call.args[0])
        self.assertEqual({"skill_name": "demo", "model": "small"}, json.loads(call.kwargs["body"]))

    def test_renewal_cannot_switch_nodes(self) -> None:
        self.task.expires = 0
        self.auth.request_json.return_value = dict(self.grant, node_id="other")
        with self.assertRaisesRegex(RuntimeError, "reassignment"):
            self.task.api()
        self.assertTrue(self.auth.request_json.call_args.args[0].endswith("/refresh/"))

    def test_event_reconnect(self) -> None:
        states = [{"status": "running"}, {"status": "running"}, {"status": "succeeded"}]
        streams = [io.BytesIO(b'data: {"type":"running","data":{},"id":4}\n\n'),
                   io.BytesIO(b'data: {"type":"succeeded","data":{},"id":5}\n\n')]
        with patch.object(self.task, "api", side_effect=states), patch.object(self.task, "open", side_effect=streams) as events:
            self.assertEqual("succeeded", self.task.wait(10, 1)["status"])
            self.assertEqual("4", events.call_args.kwargs["headers"]["Last-Event-ID"])


if __name__ == "__main__":
    unittest.main()
