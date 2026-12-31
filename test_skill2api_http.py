#!/usr/bin/env python3
"""End-to-end HTTP smoke test for Huabot Skill2API."""

from __future__ import annotations

import argparse
from dataclasses import dataclass
import json
import http.client
import os
import shutil
import re
import stat
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
import webbrowser
from pathlib import Path
from typing import Any


DEFAULT_BASE_URL = "https://huabot.com"
DEFAULT_CLIENT_ID = "kRP-pREgGsmqLNlFeWKiJDGmS7JbSJob"
SCOPES = "skill2api offline_access"
DEFAULT_TOKEN_FILE = (
    Path(os.environ.get("XDG_STATE_HOME", Path.home() / ".local" / "state"))
    / "skill2api-http"
    / "token.json"
)
TOKEN_REFRESH_LEEWAY_SECONDS = 60


class HTTPError(RuntimeError):
    """An HTTP failure whose status code can be handled by callers."""

    def __init__(self, code: int, url: str, detail: str) -> None:
        super().__init__(f"HTTP {code} {url}: {detail}")
        self.code = code


@dataclass
class OAuthToken:
    """OAuth credentials retained locally for one client and API origin."""

    access_token: str
    refresh_token: str | None
    expires_at: float | None
    revoke_endpoint: str | None
    token_endpoint: str | None


def save_token(
    token_file: Path,
    *,
    base_url: str,
    client_id: str,
    access_token: str,
    refresh_token: str | None,
    expires_at: float | None,
    revoke_endpoint: str | None,
    token_endpoint: str | None,
) -> None:
    """Atomically persist an OAuth token in an owner-readable-only file."""
    token_file.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    payload = {
        "base_url": base_url,
        "client_id": client_id,
        "access_token": access_token,
        "refresh_token": refresh_token,
        "expires_at": expires_at,
        "revoke_endpoint": revoke_endpoint,
        "token_endpoint": token_endpoint,
    }
    descriptor, temporary_name = tempfile.mkstemp(prefix=".token-", dir=token_file.parent)
    temporary_file = Path(temporary_name)
    try:
        os.fchmod(descriptor, 0o600)
        with os.fdopen(descriptor, "w", encoding="utf-8") as handle:
            json.dump(payload, handle)
            handle.write("\n")
        os.replace(temporary_file, token_file)
    finally:
        if temporary_file.exists():
            temporary_file.unlink()


def load_token(token_file: Path, *, base_url: str, client_id: str) -> OAuthToken:
    """Load a token only when it belongs to the requested OAuth client."""
    if not token_file.is_file() or token_file.is_symlink():
        raise RuntimeError("Not logged in. Run with --login first.")
    if stat.S_IMODE(token_file.stat().st_mode) & 0o077:
        raise RuntimeError(f"Token file has unsafe permissions: {token_file}")
    try:
        payload = json.loads(token_file.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise RuntimeError(f"Could not read token file: {token_file}") from exc
    if not isinstance(payload, dict):
        raise RuntimeError(f"Invalid token file: {token_file}")
    if payload.get("base_url") != base_url or payload.get("client_id") != client_id:
        raise RuntimeError("Saved token is for a different base URL or client ID. Run with --login.")
    token = payload.get("access_token")
    if not isinstance(token, str) or not token:
        raise RuntimeError(f"Invalid token file: {token_file}")
    def optional_string(name: str) -> str | None:
        value = payload.get(name)
        return value if isinstance(value, str) and value else None

    expires_at = payload.get("expires_at")
    return OAuthToken(
        access_token=token,
        refresh_token=optional_string("refresh_token"),
        expires_at=float(expires_at) if isinstance(expires_at, (int, float)) else None,
        revoke_endpoint=optional_string("revoke_endpoint"),
        token_endpoint=optional_string("token_endpoint"),
    )


def remove_token(token_file: Path) -> None:
    """Remove the local token after logout without touching unrelated files."""
    if token_file.is_file() and not token_file.is_symlink():
        token_file.unlink()


def request_json(
    url: str,
    *,
    method: str = "GET",
    headers: dict[str, str] | None = None,
    body: bytes | None = None,
    timeout: int = 300,
) -> dict[str, Any]:
    request = urllib.request.Request(
        url, data=body, headers=headers or {}, method=method
    )
    try:
        with OPENER.open(request, timeout=timeout) as response:
            raw = response.read()
    except urllib.error.HTTPError as exc:
        detail = exc.read().decode("utf-8", errors="replace")
        raise HTTPError(exc.code, url, detail) from exc
    try:
        value = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"Expected JSON from {url}") from exc
    if not isinstance(value, dict):
        raise RuntimeError(f"Expected JSON object from {url}")
    return value


def form_body(fields: dict[str, str]) -> bytes:
    return urllib.parse.urlencode(fields).encode("utf-8")


class AuthenticatedClient:
    """Refresh and persist OAuth credentials around authenticated requests."""

    def __init__(self, token_file: Path, base_url: str, client_id: str, token: OAuthToken) -> None:
        self.token_file = token_file
        self.base_url = base_url
        self.client_id = client_id
        self.token = token

    def save(self) -> None:
        save_token(
            self.token_file,
            base_url=self.base_url,
            client_id=self.client_id,
            access_token=self.token.access_token,
            refresh_token=self.token.refresh_token,
            expires_at=self.token.expires_at,
            revoke_endpoint=self.token.revoke_endpoint,
            token_endpoint=self.token.token_endpoint,
        )

    def refresh(self) -> None:
        if not self.token.refresh_token:
            raise RuntimeError("OAuth access token expired. Run with --login to authorize again.")
        response = request_json(
            self.token.token_endpoint or f"{self.base_url}/oauth/token",
            method="POST",
            headers={"Content-Type": "application/x-www-form-urlencoded"},
            body=form_body({
                "grant_type": "refresh_token",
                "client_id": self.client_id,
                "refresh_token": self.token.refresh_token,
            }),
        )
        access_token = response.get("access_token")
        if not isinstance(access_token, str) or not access_token:
            raise RuntimeError("OAuth token refresh returned no access token")
        rotated_refresh = response.get("refresh_token")
        if rotated_refresh is not None and (not isinstance(rotated_refresh, str) or not rotated_refresh):
            raise RuntimeError("OAuth token refresh returned an invalid refresh token")
        expires_in = response.get("expires_in")
        self.token.access_token = access_token
        if isinstance(rotated_refresh, str):
            self.token.refresh_token = rotated_refresh
        self.token.expires_at = time.time() + float(expires_in) if isinstance(expires_in, (int, float)) else None
        self.save()

    def ensure_fresh_token(self) -> None:
        if self.token.expires_at is not None and time.time() >= self.token.expires_at - TOKEN_REFRESH_LEEWAY_SECONDS:
            self.refresh()

    def request_json(self, url: str, **kwargs: Any) -> dict[str, Any]:
        self.ensure_fresh_token()
        headers = dict(kwargs.pop("headers", {}))
        headers["Authorization"] = f"Bearer {self.token.access_token}"
        try:
            return request_json(url, headers=headers, **kwargs)
        except HTTPError as exc:
            if exc.code != 401:
                raise
        self.refresh()
        retry_headers = dict(headers)
        retry_headers["Authorization"] = f"Bearer {self.token.access_token}"
        return request_json(url, headers=retry_headers, **kwargs)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """Keep bearer credentials on their designated origin."""

    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None


OPENER = urllib.request.build_opener(NoRedirect())


class DirectTask:
    """Use Myna only for task allocation and renewal."""

    def __init__(self, auth: AuthenticatedClient, *, request_id: str = "", **metadata: Any):
        self.auth = auth
        self.request_id = request_id
        self.node_id = ""
        self.last_event = 0
        self.authorize(metadata)

    def authorize(self, metadata: dict[str, Any] | None = None) -> None:
        """Renew only on the assigned machine."""
        action = "refresh" if self.request_id else "allocate"
        grant = self.auth.request_json(
            f"{self.auth.base_url}/api/skill2api/{action}/",
            method="POST", headers={"Content-Type": "application/json"},
            body=json.dumps({"request_id": self.request_id} if self.request_id else metadata).encode(),
        )
        url = urllib.parse.urlsplit(grant["endpoint"])
        if url.scheme != "https" or not url.hostname or url.username or url.path or url.query or url.fragment:
            raise RuntimeError("Expected an HTTPS worker origin")
        if self.request_id and self.request_id != grant["request_id"]:
            raise RuntimeError("Unexpected task identity")
        if self.node_id and self.node_id != grant["node_id"]:
            raise RuntimeError("Unexpected node reassignment")
        self.request_id = grant["request_id"]
        self.node_id = grant["node_id"]
        self.endpoint = grant["endpoint"]
        self.token = grant["access_token"]
        self.expires = time.monotonic() + grant["expires_in"] - 30

    def open(self, suffix: str, *, create: bool = False, body: Any = None,
             headers: dict[str, str] | None = None, timeout: int = 300) -> Any:
        """Send only the scoped bearer credential to the worker."""
        if time.monotonic() >= self.expires:
            self.authorize()
        url = self.endpoint + "/v1/tasks"
        if not create:
            url += "/" + self.request_id + suffix
        for attempt in range(2):
            req = urllib.request.Request(
                url, data=body() if callable(body) else body,
                headers={**(headers or {}), "Authorization": "Bearer " + self.token},
            )
            try:
                return OPENER.open(req, timeout=timeout)
            except urllib.error.HTTPError as exc:
                if exc.code != 401 or attempt:
                    raise HTTPError(exc.code, url, exc.read(4096).decode(errors="replace")) from exc
                exc.close()
                self.authorize()
        raise RuntimeError("Task authorization failed")

    def api(self, suffix: str = "", *, create: bool = False, **body: Any) -> Any:
        """Decode the native HTTP data envelope."""
        payload = json.dumps(body).encode() if body or create or suffix in ("/start", "/terminate") else None
        with self.open(suffix, create=create, body=payload, headers={"Content-Type": "application/json"}) as r:
            return json.load(r)["data"]

    def upload(self, path: Path, name: str) -> None:
        """Stream a local file into this task's inputs directory."""
        if not re.fullmatch(r"[a-zA-Z0-9_.-]+", name):
            raise ValueError("Invalid upload name")
        boundary = os.urandom(16).hex()
        prefix = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{name}"\r\n'
                  'Content-Type: application/octet-stream\r\n\r\n').encode()
        end = f"\r\n--{boundary}--\r\n".encode()

        def chunks() -> Any:
            yield prefix
            with path.open("rb") as source:
                while chunk := source.read(1024 * 1024):
                    yield chunk
            yield end

        with self.open("/files", body=chunks, headers={
            "Content-Type": f"multipart/form-data; boundary={boundary}",
            "Content-Length": str(len(prefix) + path.stat().st_size + len(end)),
        }) as response:
            json.load(response)

    def wait(self, timeout: int, retry: int) -> dict[str, Any]:
        """Replay public events after a disconnect and handle pending input."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            try:
                state = self.api()
                if state["status"] == "waiting_for_input":
                    answer = choose_answer(state.get("question"), state.get("options"))
                    self.api("/resume", answer=answer)
                    continue
                if state["status"] not in ("queued", "running"):
                    return state
                with self.open("/events", headers={"Last-Event-ID": str(self.last_event)}, timeout=35) as stream:
                    for line in stream:
                        if time.monotonic() >= deadline:
                            raise RuntimeError("Task timed out")
                        if not line.startswith(b"data: "):
                            continue
                        event = json.loads(line[6:])
                        self.last_event = event["id"]
                        print(event["type"], event["data"], flush=True)
                        if event["type"] in ("succeeded", "failed", "terminated", "interrupted", "waiting_for_input"):
                            break
            except (OSError, http.client.IncompleteRead):
                time.sleep(retry)
        raise RuntimeError("Task timed out")

    def download_video(self, output: Path) -> None:
        """Download a result directly, excluding input and scratch files."""
        videos = [f for f in self.api("/files") if f["path"].lower().endswith(".mp4")
                  and not f["path"].startswith(("inputs/", "work/"))]
        if not videos:
            raise RuntimeError("Worker reported no MP4 result")
        video = max(videos, key=lambda f: (f["path"].startswith("outputs/"), f["modified_at"]))
        name = Path(video["path"]).name
        output.mkdir(parents=True, exist_ok=True)
        destination = output / name
        with self.open("/files/" + urllib.parse.quote(video["path"])) as src:
            with tempfile.NamedTemporaryFile(dir=output, delete=False) as temp:
                try:
                    shutil.copyfileobj(src, temp)
                    if temp.tell() != video["size"]:
                        raise RuntimeError("Incomplete download")
                except BaseException:
                    Path(temp.name).unlink(missing_ok=True)
                    raise
            os.replace(temp.name, destination)
        print(destination)


def choose_answer(question: Any, options: Any) -> str:
    """Read a non-empty interactive answer, constraining listed options locally."""
    prompt = str(question) if isinstance(question, str) and question.strip() else "Task needs input"
    print(f"\n{prompt}")
    choices = [option for option in options if isinstance(option, str)] if isinstance(options, list) else []
    if choices:
        for index, option in enumerate(choices, start=1):
            print(f"  {index}. {option}")
        while True:
            try:
                answer = input(f"Select an option [1-{len(choices)}]: ").strip()
            except EOFError as exc:
                raise RuntimeError("Input stream closed while selecting an option") from exc
            if answer.isdigit() and 1 <= int(answer) <= len(choices):
                return choices[int(answer) - 1]
            if answer in choices:
                return answer
            print("Enter an option number or its exact value.", file=sys.stderr)

    while True:
        try:
            answer = input("Answer: ").strip()
        except EOFError as exc:
            raise RuntimeError("Input stream closed while entering an answer") from exc
        if answer:
            return answer
        print("An answer is required.", file=sys.stderr)


def parse_arguments() -> argparse.Namespace:
    """Parse and validate the local media and execution options."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("video", nargs="?", type=Path)
    parser.add_argument("image", nargs="?", type=Path)
    parser.add_argument("--base-url", default=DEFAULT_BASE_URL)
    parser.add_argument("--client-id", default=DEFAULT_CLIENT_ID)
    parser.add_argument("--token-id", type=int)
    parser.add_argument("--model", default="qwen3.8-flash")
    parser.add_argument("--output", type=Path, default=Path("skill2api-result"))
    parser.add_argument("--token-file", type=Path, default=DEFAULT_TOKEN_FILE)
    parser.add_argument("--poll-seconds", type=int, default=5)
    parser.add_argument("--poll-timeout", type=int, default=1800)
    authentication = parser.add_mutually_exclusive_group()
    authentication.add_argument(
        "--login",
        action="store_true",
        help="authorize in the browser and save the access token",
    )
    authentication.add_argument(
        "--logout",
        action="store_true",
        help="revoke and remove the saved access token",
    )
    parser.add_argument("--request-id", help="resume this existing Skill2API request")
    parser.add_argument(
        "--download-video",
        metavar="REQUEST_ID",
        help="download the final MP4 from an already-succeeded Skill2API request",
    )
    continuation = parser.add_mutually_exclusive_group()
    continuation.add_argument(
        "--answer",
        metavar="ANSWER",
        help="answer a pending question for --request-id",
    )
    continuation.add_argument(
        "--append-prompt",
        metavar="TEXT",
        help="append an instruction to a resumable --request-id task",
    )
    continuation.add_argument(
        "--terminate",
        action="store_true",
        help="terminate the --request-id task without resuming it",
    )
    args = parser.parse_args()
    if args.login or args.logout:
        if any(
            (
                args.video,
                args.image,
                args.request_id,
                args.download_video,
                args.answer,
                args.append_prompt,
                args.terminate,
            )
        ):
            parser.error("--login and --logout cannot be combined with task options")
        return args
    if args.request_id and args.download_video:
        parser.error("--request-id and --download-video cannot be used together")
    if args.download_video:
        if args.answer or args.append_prompt or args.terminate:
            parser.error("--answer, --append-prompt, and --terminate require --request-id")
        if args.video or args.image:
            parser.error("video and image are only valid when creating a new request")
    elif args.request_id:
        if args.video or args.image:
            parser.error("video and image are only valid when creating a new request")
    else:
        if args.answer or args.append_prompt or args.terminate:
            parser.error("--answer, --append-prompt, and --terminate require --request-id")
        if not args.video or not args.image:
            parser.error("video and image are required when creating a new request")
        if not args.video.is_file() or not args.image.is_file():
            parser.error("video and image must be existing files")
    if args.poll_seconds <= 0 or args.poll_timeout <= 0:
        parser.error("poll-seconds and poll-timeout must be positive")
    return args


def poll_device_token(device: dict[str, Any], token_endpoint: str, client_id: str) -> dict[str, Any]:
    """Wait for the browser-approved OAuth device grant."""
    deadline = time.monotonic() + int(device.get("expires_in", 600))
    interval = max(3, int(device.get("interval", 3)))
    while time.monotonic() < deadline:
        time.sleep(interval)
        try:
            response = request_json(
                token_endpoint,
                method="POST",
                headers={"Content-Type": "application/x-www-form-urlencoded"},
                body=form_body(
                    {
                        "grant_type": "urn:ietf:params:oauth:grant-type:device_code",
                        "client_id": client_id,
                        "device_code": device["device_code"],
                    }
                ),
            )
        except RuntimeError as exc:
            if "authorization_pending" in str(exc):
                continue
            raise
        if response.get("error") == "authorization_pending":
            continue
        if response.get("error"):
            raise RuntimeError(f"OAuth failed: {response['error']}")
        if not isinstance(response.get("access_token"), str) or not response["access_token"]:
            raise RuntimeError("OAuth response returned no access token")
        print(f"OAuth authorized; scope={response.get('scope', '')}")
        return response
    raise RuntimeError("OAuth authorization timed out")


def authorize_device(base_url: str, client_id: str) -> OAuthToken:
    """Start browser device authorization and return its access token."""
    metadata = request_json(f"{base_url}/.well-known/oauth-authorization-server")
    device = request_json(
        metadata["device_authorization_endpoint"],
        method="POST",
        headers={"Content-Type": "application/x-www-form-urlencoded"},
        body=form_body(
            {"client_id": client_id, "scope": SCOPES, "completion_action": "close"}
        ),
    )
    verification_url = device.get("verification_uri_complete") or device["verification_uri"]
    print(f"Open and approve OAuth authorization:\n{verification_url}")
    webbrowser.open(verification_url)
    response = poll_device_token(device, metadata["token_endpoint"], client_id)
    expires_in = response.get("expires_in")
    return OAuthToken(
        access_token=response["access_token"],
        refresh_token=response.get("refresh_token") if isinstance(response.get("refresh_token"), str) else None,
        expires_at=time.time() + float(expires_in) if isinstance(expires_in, (int, float)) else None,
        revoke_endpoint=metadata.get("revocation_endpoint") if isinstance(metadata.get("revocation_endpoint"), str) else None,
        token_endpoint=metadata["token_endpoint"],
    )


def build_hypit_prompt(video_url: str, image_url: str) -> str:
    """Build the requested Hypit clone instruction from uploaded source URLs."""
    return f"""
$hypit 克隆视频 {video_url} 替换商品为 {image_url} 替换人物为 公开的虚拟人像: asset://asset-20260720205609-dvhxr

视频里面有人脸，你不能通过编辑的方式制作视频

尺寸 480p  9:16

预算 2 美金

"""


def revoke_token(base_url: str, revoke_endpoint: str | None, client_id: str, token: str) -> None:
    """Best-effort OAuth cleanup that cannot mask the task result."""
    try:
        request_json(
            revoke_endpoint or f"{base_url}/oauth/revoke",
            method="POST",
            headers={"Content-Type": "application/x-www-form-urlencoded"},
            body=form_body({"client_id": client_id, "token": token}),
        )
        print("OAuth token revoked")
    except Exception as exc:  # pragma: no cover - cleanup must not hide the result
        print(f"Warning: token revocation failed: {exc}", file=sys.stderr)


def main() -> int:
    """Run the authenticated upload, generation, interaction, and download flow."""
    args = parse_arguments()

    base_url = args.base_url.rstrip("/")
    if args.login:
        token = authorize_device(base_url, args.client_id)
        save_token(
            args.token_file,
            base_url=base_url,
            client_id=args.client_id,
            access_token=token.access_token,
            refresh_token=token.refresh_token,
            expires_at=token.expires_at,
            revoke_endpoint=token.revoke_endpoint,
            token_endpoint=token.token_endpoint,
        )
        print(f"Login saved to {args.token_file}")
        return 0
    if args.logout:
        token = load_token(
            args.token_file, base_url=base_url, client_id=args.client_id
        )
        try:
            revoke_token(base_url, token.revoke_endpoint, args.client_id, token.refresh_token or token.access_token)
        finally:
            remove_token(args.token_file)
        print("Logged out")
        return 0

    auth = AuthenticatedClient(
        args.token_file,
        base_url,
        args.client_id,
        load_token(args.token_file, base_url=base_url, client_id=args.client_id),
    )
    if args.download_video or args.request_id:
        task = DirectTask(auth, request_id=args.download_video or args.request_id)
        if args.terminate:
            print(task.api("/terminate")["status"])
            return 0
        if args.answer:
            task.api("/resume", answer=args.answer)
        elif args.append_prompt:
            task.api("/messages", instruction=args.append_prompt)
    else:
        task = DirectTask(auth, skill_name="hypit", model=args.model, token_id=args.token_id)
        print(f"request_id={task.request_id}, node_id={task.node_id}", flush=True)
        video = "video" + args.video.suffix
        image = "image" + args.image.suffix
        task.api(create=True, request_id=task.request_id, skill_name="hypit", model=args.model,
                 prompt=build_hypit_prompt("inputs/" + video, "inputs/" + image), auto_start=False)
        task.upload(args.video, video)
        task.upload(args.image, image)
        task.api("/start")
    status = task.api() if args.download_video else task.wait(args.poll_timeout, args.poll_seconds)
    if status["status"] != "succeeded":
        raise RuntimeError(f"Skill2API {status['status']}: {status.get('error', '')}")
    task.download_video(args.output)
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (KeyError, RuntimeError, urllib.error.URLError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        raise SystemExit(1)
