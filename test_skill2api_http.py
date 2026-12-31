#!/usr/bin/env python3
"""End-to-end HTTP smoke test for Huabot Skill2API."""

from __future__ import annotations

import argparse
import base64
import getpass
import http.client
import json
import os
import re
import shutil
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any


MYNA_URL = "https://huabot.com"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """Keep authenticated requests on their designated origin."""

    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None


OPENER = urllib.request.build_opener(NoRedirect())


class WorkerKey:
    """Encrypt a user-supplied provider key for a single worker."""

    def __init__(self, api_key: str, myna_url: str = MYNA_URL) -> None:
        try:
            from cryptography.hazmat.primitives.asymmetric import rsa
            from cryptography.hazmat.primitives.serialization import load_pem_public_key
        except ImportError as exc:
            raise RuntimeError("Install cryptography to encrypt the model API key") from exc

        myna_url = myna_url.rstrip("/")
        url = urllib.parse.urlsplit(myna_url)
        if (url.scheme != "https" or not url.hostname or url.username is not None
                or url.path or url.query or url.fragment):
            raise ValueError("Expected an HTTPS Myna origin")
        with OPENER.open(f"{myna_url}/api/skill2api/public-key/", timeout=10) as response:
            record = json.load(response)
        self.endpoint = record["worker"]
        worker = urllib.parse.urlsplit(self.endpoint)
        if (worker.scheme not in ("http", "https") or not worker.hostname or worker.username is not None
                or worker.path or worker.query or worker.fragment or worker.port == 0):
            raise ValueError("Invalid worker address from Myna")
        key = load_pem_public_key(record["public_key"].encode())
        if not isinstance(key, rsa.RSAPublicKey) or key.key_size < 3072:
            raise RuntimeError("Expected an RSA public key of at least 3072 bits")
        if (not api_key or len(api_key) > key.key_size // 8 - 66
                or not all(33 <= ord(ch) <= 126 for ch in api_key)):
            raise RuntimeError("Invalid model API key length or format")
        self.public_key = key
        self._key = api_key.encode("ascii")

    def authorization(self, method: str, target: str) -> str:
        """Bind a fresh encrypted credential to this exact request."""
        from cryptography.hazmat.primitives import hashes
        from cryptography.hazmat.primitives.asymmetric import padding

        stamp = int(time.time())
        label = f"skill2api-v1\n{stamp}\n{method}\n{target}".encode()
        ciphertext = self.public_key.encrypt(
            self._key, padding.OAEP(mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(), label=label)
        )
        encoded = base64.urlsafe_b64encode(ciphertext).rstrip(b"=").decode("ascii")
        return f"Skill2API-Key {stamp}.{encoded}"


class DirectTask:
    """Send task data directly to the selected worker."""

    def __init__(self, auth: WorkerKey, *, request_id: str = ""):
        self.auth = auth
        self.request_id = request_id
        self.last_event = 0

    def open(self, suffix: str, *, create: bool = False, body: Any = None, method: str | None = None,
             headers: dict[str, str] | None = None, timeout: int = 300) -> Any:
        """Encrypt the credential for the exact path and HTTP method."""
        url = self.auth.endpoint + "/v1/tasks"
        if not create:
            url += "/" + self.request_id + suffix
        req = urllib.request.Request(url, data=body, method=method, headers=headers or {})
        req.add_unredirected_header("Authorization", self.auth.authorization(req.get_method(), req.selector))
        try:
            return OPENER.open(req, timeout=timeout)
        except urllib.error.HTTPError as exc:
            detail = exc.read(4096).decode(errors="replace")
            raise RuntimeError(f"Worker HTTP {exc.code}: {detail}") from exc

    def api(self, suffix: str = "", *, create: bool = False, **body: Any) -> Any:
        """Decode the native HTTP data envelope."""
        payload = json.dumps(body).encode() if body or create or suffix in ("/start", "/terminate") else None
        with self.open(suffix, create=create, body=payload, headers={"Content-Type": "application/json"}) as r:
            data = json.load(r)["data"]
            if create:
                self.request_id = data["request_id"]
            return data

    def delete(self) -> None:
        """Remove an idle task and its files from the assigned worker."""
        with self.open("", method="DELETE") as response:
            if json.load(response)["data"]["status"] != "deleted":
                raise RuntimeError("Worker did not confirm task deletion")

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

        with self.open("/files", body=chunks(), headers={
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
    parser.add_argument("--base-url", default=MYNA_URL, help="Myna HTTPS origin for worker discovery")
    parser.add_argument("--model", default="qwen3.8-flash")
    parser.add_argument("--output", type=Path, default=Path("skill2api-result"))
    parser.add_argument("--poll-seconds", type=int, default=5)
    parser.add_argument("--poll-timeout", type=int, default=1800)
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
    continuation.add_argument(
        "--delete",
        action="store_true",
        help="permanently delete an idle --request-id task and its files",
    )
    args = parser.parse_args()
    if args.request_id and args.download_video:
        parser.error("--request-id and --download-video cannot be used together")
    if (args.delete or args.terminate or args.answer or args.append_prompt) and not args.request_id:
        parser.error("task actions require --request-id")
    if args.request_id or args.download_video:
        if args.video or args.image:
            parser.error("video and image are only valid when creating a new request")
    elif not args.video or not args.image or not args.video.is_file() or not args.image.is_file():
        parser.error("video and image must be existing files")
    if args.poll_seconds <= 0 or args.poll_timeout <= 0:
        parser.error("poll-seconds and poll-timeout must be positive")
    return args


def build_hypit_prompt(video_url: str, image_url: str) -> str:
    """Build the requested Hypit clone instruction from uploaded source URLs."""
    return f"""
$hypit 克隆视频 {video_url} 替换商品为 {image_url} 替换人物为 公开的虚拟人像: asset://asset-20260720205609-dvhxr

视频里面有人脸，你不能通过编辑的方式制作视频

尺寸 480p  9:16

预算 2 美金

"""


def main() -> int:
    """Run a task with the caller's own provider key."""
    args = parse_arguments()
    key = os.environ.get("SKILL2API_USER_API_KEY") or getpass.getpass("Model API key: ")
    auth = WorkerKey(key, args.base_url)
    task = DirectTask(auth, request_id=args.download_video or args.request_id or "")
    if task.request_id:
        if args.delete:
            task.delete()
            print(f"Deleted {task.request_id}")
            return 0
        if args.terminate:
            print(task.api("/terminate")["status"])
            return 0
        if args.answer:
            task.api("/resume", answer=args.answer)
        elif args.append_prompt:
            task.api("/messages", instruction=args.append_prompt)
    else:
        video = "video" + args.video.suffix
        image = "image" + args.image.suffix
        task.api(create=True, skill_name="hypit", model=args.model,
                 prompt=build_hypit_prompt("inputs/" + video, "inputs/" + image), auto_start=False)
        print(f"request_id={task.request_id}", flush=True)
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
    except (KeyError, RuntimeError, OSError, ValueError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        raise SystemExit(1)
