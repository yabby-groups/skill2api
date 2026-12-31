# Skill2API Usage

Skill2API runs asynchronous Codex skills in one Go process. It provides a native
HTTP API and the existing Periodic worker. Each transport calls the shared
task service directly. Use one process per output root.

## Direct HTTP with an encrypted user API key

Clients fetch the worker address and its public key together from Myna
over HTTPS. Clients send all task requests directly to the worker. The worker
uses Periodic only for delayed cleanup in HTTP mode. Keep the existing
`PERIODIC_PORT`, `SKILL2API_NODE_ID`, `TASK_PREFIX` and Periodic RSA settings.

Keep a persistent RSA private key on the worker outside the output and
skills directories. Generate it once with permissions 0600. Publish its
public PEM in Myna's `SKILL2API_PUBLIC_KEYS` JSON map under the single worker
origin, including the scheme and port, without a trailing slash.

```bash
umask 077
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -out worker.pem
openssl pkey -in worker.pem -pubout
```

Use the existing startup script with these environment settings. Set a
stable private `SKILL2API_HTTP_API_KEY` of at least 32 random characters.
It protects ownership tags and permits operator health and skill checks.
Changing it prevents access to existing tasks. Keep debug logging off.

```bash
export SKILL2API_MODE=http
export SKILL2API_BYOK=true
export SKILL2API_BYOK_PRIVATE_KEY_FILE="$PWD/worker.pem"
export SKILL2API_HTTP_ADDR=0.0.0.0:18080
export SKILL2API_OUTPUT_ROOT=output
export SKILL2API_SKILLS_DIR=skills
export SKILL2API_CODEX_DOCKER=true
export OPENAI_BASE_URL=https://api.huabot.com/v1
```

Restrict the listener to trusted clients. Plain HTTP protects only the
encrypted API key. Files, prompts and responses can be read or changed in
transit. Use a private network or HTTPS for sensitive tasks. The configured
model provider receives the key and must support GET /models and Responses.

The Python example fetches `GET /api/skill2api/public-key/`
from `https://huabot.com` (override with `--base-url`). The client prompts
for the user key or reads `SKILL2API_USER_API_KEY`. No local key file is
needed. The video example runs hypit and can incur charges.

```bash
python3 -m pip install cryptography
python3 test_skill2api_http.py video.mp4 image.png
python3 test_skill2api_http.py --request-id TASK_ID --delete
```

### HTTP protocol

For user-key mode omit `request_id` on creation. Read the assigned ID from
`data.request_id`. Each request carries a freshly encrypted credential in
`Authorization: Skill2API-Key <unix-seconds>.<ciphertext>`. Use RSA-OAEP
with SHA-256 and MGF1-SHA256. The plaintext is the printable ASCII model
key (up to 318 bytes with RSA-3072). Encode the ciphertext as unpadded
base64url. The OAEP label is the following UTF-8 string with LF separators
and no trailing newline.

```text
skill2api-v1
<unix-seconds>
<uppercase HTTP method>
<escaped path including any query>
```

The worker allows 60 seconds of clock skew and rejects reused ciphertext
within a process. Always generate new ciphertext on retry or SSE reconnect.
HTTPS protects the request body and response. The worker uses the decrypted
key in memory for provider requests and execution. The private task status
records a task-specific HMAC ownership tag. The original key is required
again after a restart or resume. The tag cannot recover the key. Other keys
cannot list, read, modify or delete this user's tasks. Avoid including keys
in prompts or input files.

## HTTP task deletion

HTTP uses the same [delayed cleanup](#cleanup-expired-tasks) as Periodic tasks.

`DELETE /v1/tasks/{id}` removes the idle task immediately, including its
workspace, metadata, event journal, private logs and Codex session.
A busy task returns 409. A completed deletion returns
`{"data":{"status":"deleted"}}`. Client downloads remain untouched.

## Start HTTP

Configure [Periodic](#periodic-prerequisites) for cleanup. Build with Go 1.25.4 or newer. Install a Codex CLI supporting `exec --json`
and `exec resume`, configure provider authentication for the worker, and install
at least one `skills/<name>/SKILL.md`. The example assumes a local authenticated
Codex setup. The worker assigns a dedicated HOME to each task. An explicitly
inherited CODEX_HOME overrides that separation for native Codex sessions.
Prefer a service account with an appropriate provider configuration. For
untrusted workloads use the Docker runner with restricted network access and
a dedicated output volume. The native Codex workspace-write sandbox limits
writes and permits reading host files.

```bash
go build -o skill2api .
export SKILL2API_MODE=http
export SKILL2API_OUTPUT_ROOT="$PWD/output"
export SKILL2API_SKILLS_DIR="$PWD/skills"
export SKILL2API_HTTP_ADDR=127.0.0.1:8080
# Supply SKILL2API_HTTP_API_KEY through your secret manager for remote access.
# For a trusted, local, logged-in CLI only, you can explicitly share its home.
# export CODEX_HOME="$HOME/.codex"
./skill2api
```

| Variable | Behavior |
| --- | --- |
| `SKILL2API_MODE` | `periodic` by default. `http` registers only the cleanup function with Periodic. `both` registers all Periodic functions and serves HTTP. HTTP remains available during connection retries. |
| `SKILL2API_HTTP_ADDR` | Default `127.0.0.1:8080`. A non-loopback listener requires a key. |
| `SKILL2API_HTTP_API_KEY` | In HTTP mode without BYOK, all routes with a configured key require `Authorization: Bearer <key>`. Without it only direct local clients without Origin are accepted. Set a key behind a proxy and terminate TLS before exposing the service externally. One key grants access to all HTTP tasks. |
| `SKILL2API_FETCH_ALLOWED_ORIGINS` | Comma-separated exact internal origins such as `https://files.internal:8443,http://127.0.0.1:9001`. Empty by default. No paths, wildcards or credentials. |
| `SKILL2API_CODEX_TIMEOUT_SECONDS` | Positive seconds per turn. The default is 21600 (six hours). |

The existing Codex, Docker and skill settings apply to both transports.
The service limits concurrent HTTP file transfers to eight. Task execution has no separate concurrency limit.
A business system should archive originals and final results before expiry.
Use separate request IDs across transports. HTTP only exposes HTTP-created
tasks. It never calls the Periodic file functions or temporary upload service.

## HTTP examples

Run these in Bash. Supply the same key as the server if configured. Replace
`demo` with an installed skill listed by the second command. JSON results use
`{"data":...}`, errors use `{"error":{"code":409,"message":"..."}}`.
An accepted request (202) can still fail during execution. JSON requests are
limited to 2 MiB. Upload large inputs separately.

```bash
base=http://127.0.0.1:8080
auth=()
if [[ -n "${SKILL2API_HTTP_API_KEY:-}" ]]; then
  auth=(-H "Authorization: Bearer $SKILL2API_HTTP_API_KEY")
fi
api() { curl -sS "${auth[@]}" "$@"; }
api "$base/health"
api "$base/v1/skills"
api "$base/v1/tasks" --json '{"request_id":"job-1","skill_name":"demo","prompt":"Read the inputs and save outputs/summary.csv","auto_start":false}'
task="$base/v1/tasks/job-1"
api "$task/files" -F 'files=@报价表.xlsx' -F 'files=@notes.txt'
api "$task/messages" --json '{"instruction":"Include a column for source file."}'
api -X POST "$task/start"
api "$base/v1/tasks"
api "$task"
# No input files required. The optional model is passed to Codex.
api "$base/v1/tasks" --json '{"request_id":"job-2","skill_name":"demo","prompt":"Write a greeting in outputs/hello.txt","auto_start":true}'
```

`request_id`, `skill_name` and `prompt` are required. `model` is optional.
`auto_start` defaults to false. A duplicate ID returns 409. A draft stays
`created` until started. Requests transition through `queued`, `running`,
then `waiting_for_input`, `succeeded`, `failed`, `interrupted` or `terminated`.
Read `transferring`, `transfer_error` and `messages` on the task itself.

### Direct URL inputs and HTTP downloads

```bash
api "$base/v1/tasks" --json '{"request_id":"job-3","skill_name":"demo","prompt":"Summarize the input","files":[{"url":"https://example.com/quote.xlsx","name":"报价表.xlsx"}],"auto_start":true}'
# Add inputs to an idle task, including after failure or completion.
api "$task/files/fetch" --json '{"files":[{"url":"https://example.com/more.xlsx","name":"more.xlsx"}]}'
api "$task/files"
api "$task/files/outputs/summary.csv" -o summary.csv
api -I "$task/files/outputs/summary.csv"
api -r 0-127 "$task/files/outputs/summary.csv"
api -C - "$task/files/outputs/summary.csv" -o summary.csv
api "$base/v1/tasks/job-2/files/outputs/hello.txt?inline=1"
```

Use valid HTTP(S) GET URLs, including signed query parameters. Downloads run
asynchronously with a six-hour transfer batch timeout and at most five redirects.
Every hop checks DNS results and connects directly to a validated IP. Private
and loopback targets require explicit authorization. Link-local and cloud
metadata targets remain blocked. URLs are held in memory during transfer.
Avoid putting signed URLs in prompts, filenames or shell history.
Creation with files and auto-start queues execution only after all inputs
arrive. A failed fetch leaves the task idle. Check `transfer_error`, retry
missing inputs and start explicitly. The fetch endpoint never starts a turn.

Multipart uploads and remote inputs stream to disk, up to and including
1 GiB per file. Use plain filenames, including UTF-8 Chinese names. Finalized
files appear under `inputs/` without overwriting earlier files. A failed
batch keeps completed files. Oversize uploads return 413 and insufficient disk
space returns 507. Wait for transfers to finish before starting or resuming.
Codex uses `<root>/<id>/workspace` (Docker `/workspace`), with `outputs/`
for results and `work/` for intermediate files. Existing skills can still
write in the workspace root. Input contents stay on disk.

The file list includes `name`, `path`, `size`, MIME `type`, `modified_at` and a
URL-escaped relative `download_url`. Append that URL to `$base` and authenticate
as usual. GET and HEAD support byte ranges. Downloads stream arbitrary regular
artifacts, including spreadsheets, archives and media. Safe text, JSON, image
and video formats permit `?inline=1`. Hidden files, private service files,
credentials, logs and links are excluded. Keep secrets out of all artifacts.
Files are visible during execution. Skills should rename completed writes
atomically to avoid exposing partial results.

### Live output and interaction

```bash
api -N "$task/events"
# After disconnecting, use the last received id in place of 123.
api -N -H 'Last-Event-ID: 123' "$task/events"
api "$task/logs"
api "$task/resume" --json '{"answer":"Yes"}'
api "$task/messages" --json '{"instruction":"Also write outputs/summary.json"}'
api -X POST "$task/terminate"
api "$task/resume" --json '{"instruction":"Continue from the previous files."}'
api "$task/start" --json '{"restart":true,"instruction":"Use the existing partial results."}'
api -X DELETE "$task"
```

Use only the action appropriate to the current state. SSE streams remain open
across turns. Each event has an increasing, non-contiguous integer ID, type,
UTC time and data. The following illustrates the wire format.

```text
id: 123
event: output
data: {"id":123,"type":"output","at":"2026-01-01T00:00:00Z","data":{"text":"Reading the inputs."}}

```

Clients independently replay events after their last ID. A comment heartbeat
runs every 15 seconds. Disconnecting leaves the task running. Disable reverse
proxy buffering. `logs` streams the same sanitized journal as NDJSON even in
debug mode. Codex publishes completed public message items, tool types and
phases, file changes and turn progress. No token-by-token output is assumed.
Transfer progress gives actual bytes with total -1 for unknown length.
Oversized individual diagnostic lines over 8 MiB may be omitted. Display
limits never set a task budget.

- Submit an `answer` during `waiting_for_input`. The same two-line Codex
  marker documented below applies. Answers and instructions are exclusive.
- Send `instruction` through `messages` before start or while running.
  The CLI cannot inject into an active turn. A receipt emits
  `message_received` and `message_pending`. Pending instructions join the next
  turn after success or accompany the next answer. `message_applied` means
  that turn returned successfully, including a new clarification. A failed
  or terminated turn marks messages `message_failed`. Verify results separately.
- After success use `messages` or `resume` with an instruction. Failed,
  interrupted or terminated tasks with a saved session also support resume.
  Answering a pending question without a saved session marks the task failed.
  Other missing sessions give 409. If restoration fails, explicitly start with
  `restart:true` to use the original prompt and existing files in a new
  session. Prior files and logs persist. This does not replay failed messages.
- Concurrent execution and transfers on the same task conflict. Use DELETE
  only for idle tasks. It permanently removes the task, private per-task
  session and artifacts. Server restart recovers abandoned attempts as
  interrupted with a session, otherwise failed. Re-submit interrupted URLs.

## Periodic prerequisites

- All modes require `PERIODIC_PORT` and a unique, stable `SKILL2API_NODE_ID`.
  Set `PERIODIC_RSA_PRIVATE_KEY_PATH` and `PERIODIC_RSA_PUBLIC_KEY_PATH`
  unless the server uses plain mode (`PERIODIC_RSA_MODE=0`).
- HTTP mode registers only `skill2api_cleanup:<node_id>`. The other modes
  register the shared `skill2api_generate` entrypoint and these functions:
  `skill2api_status:<node_id>`, `skill2api_file:<node_id>`,
  `skill2api_file_delivery:<node_id>`,
  `skill2api_file_delivery_status:<node_id>`, `skill2api_resume:<node_id>`,
  `skill2api_terminate:<node_id>`, and `skill2api_cleanup:<node_id>`.
  `TASK_PREFIX`, when set, precedes the base function name, for example
  `generation-skill2api_status:node-a`.
- `skill_name` is one skill name or an ordered comma-separated list. Each name
  resolves to `SKILL2API_SKILLS_DIR/<skill_name>/SKILL.md`.
- `output_dir` is a relative path inside `SKILL2API_OUTPUT_ROOT`.

The examples below use `request-1`. The Periodic job name and the payload's
`request_id` must match.

## Submit a Job

```bash
periodic run skill2api_generate request-1 \
  --workload '{
    "request_id": "request-1",
    "skill_name": "myna-health-check",
    "output_dir": "request-1",
    "prompt": "Generate the requested health-check package.",
    "environment": {
      "OPENAI_API_KEY": "provider-key-for-this-request"
    },
    "model": "gpt-6-sol",
    "force": false
  }' \
  --timeout 30
```

An accepted submission only means that the job was queued. Save its `node_id`:

```json
{"request_id":"request-1","status":"queued","node_id":"node-a"}
```

Validation failures return JSON with `status: "rejected"`, `request_id`,
`node_id`, and `error`. No generation is scheduled for a rejected submission.
The HTTP bridge preserves `request_id` on rejected or unconfirmed submissions.
An unconfirmed acknowledgement does not prove that generation was rejected;
check worker logs for that request ID before submitting another job.

All control and cleanup validation errors also complete with JSON containing
`request_id`, `status: "failed"`, and `error`; they never use a bare Periodic
failure reply. Response encoding failures return the same safe JSON envelope.
If the transport itself cannot send the reply, the worker logs `send_failed`;
the caller must treat that outcome as unconfirmed.

`skill2api_generate` is intentionally shared so Periodic can assign new work
to any available worker. All task state, generated files, logs, Codex sessions,
and cleanup remain local to that worker. Every later call for this request must
therefore use the returned node suffix. A node ID must be unique across workers;
there is no cross-node state replication or failover.

## Poll Status

```bash
periodic run skill2api_status:node-a request-1 --timeout 30
```

The status workload can be omitted; the worker derives `request_id` from the
job name. The normal states are:

| State | Meaning |
| --- | --- |
| `queued` | The job was created and is waiting to run. |
| `running` | Codex is executing the skill. |
| `interrupted` | A worker restart interrupted a saved session, or a Docker run ended without its usage summary. Resume with the saved session. |
| `waiting_for_input` | The skill asked a question and is waiting for an answer. |
| `succeeded` | The task completed successfully; `files` lists files by modification time, oldest first. |
| `failed` | Execution failed; inspect `error`, `stdout`, and `stderr`. |
| `terminated` | The task was stopped by an explicit terminate request. |
| `not_found` | No job exists for the requested ID. |

Poll every few seconds until the job reaches `succeeded`, `failed`,
`waiting_for_input`, or `terminated`. Skill2API does not fabricate percentage progress; while a
job is executing, the reliable progress signal is `running`. Each status query
also reads the current tails of `stdout.log` and `stderr.log` from the job
directory into the response's `stdout` and `stderr` fields. Each field contains
at most `SKILL2API_MAX_OUTPUT_BYTES` bytes (64 KiB by default); when older
output is omitted, the field starts with `[earlier output truncated]`.

Codex writes complete output directly to
`SKILL2API_OUTPUT_ROOT/<request_id>/stdout.log` and `stderr.log`. These files
are updated while Codex runs. The worker does not rewrite `status.json` for
output changes: `skill2api_status` reads log tails and rebuilds `files` from
the current output directory without persisting either update.
Each execution and resume starts a new section in `stdout.log` with a separator
such as `==================== SKILL2API STDOUT | resume | <UTC timestamp> ====================`.
Separators also appear in status log tails when within the configured byte limit.
Caller-provided prompts and resume answers are redacted before either log is
written. Codex session IDs are also redacted from public logs and status
responses; the worker retains the ID privately for resume.

For controlled troubleshooting, set `SKILL2API_DEBUG=true` before starting the
worker. Debug mode preserves caller prompts, resume answers, environment values,
and Codex session IDs in the worker-managed stdout/stderr logs and in the log
tails returned by `skill2api_status`. The `session_id` field itself remains
hidden from public status responses. Debug mode is read only at startup and
should be used only where these logs are access-controlled.

## Get a Generated File

Read one existing file from a task directory with its relative path. The task
may be in any state. The successful response is the file's raw binary bytes,
not JSON or Base64; use `file_path` to retain the filename.

```bash
periodic run skill2api_file:node-a request-1 \
  --workload '{"request_id":"request-1","file_path":"package/output.png"}' \
  --timeout 30 | tail -c +9 > output.png
```

The worker accepts regular files anywhere below the task output directory,
including `status.json`, `stdout.log`, and `stderr.log`. It rejects absolute
paths, traversal outside the directory, directories, and symbolic links that
resolve outside the directory. Errors are JSON objects with `request_id`,
`status`, and `error` fields. The Periodic CLI displays successful job data
with an eight-byte `Result: ` prefix; `tail -c +9` skips it. Periodic API
clients receive the unencoded job data directly.

`SKILL2API_MAX_FILE_BYTES` limits one read and defaults to 67108864 bytes
(64 MiB). Files over the limit are rejected without returning partial data.
`SKILL2API_FILE_UPLOAD_TIMEOUT_SECONDS` controls the per-attempt timeout for
temporary uploads and defaults to 45 seconds. Increase it when the upstream
file service needs longer to accept large media; retries remain limited to
three attempts.

## Asynchronous Temporary Delivery

`skill2api_file_delivery` uploads one task output without holding an HTTP
caller open. Its Periodic job name and `delivery_id` must match; its workload
also includes the source `request_id`, `file_path`, and worker-only
`environment`.

Before transferring bytes, the worker derives the Myna-compatible `file_key`
from the output and resolves any unexpired temporary object with that key.
Resolved content is reused globally. Otherwise the worker attempts the
temporary upload up to three times, with the configured per-attempt timeout.

Poll `skill2api_file_delivery_status` with the same delivery job name and a
workload containing `request_id` and `delivery_id`. It returns `queued`,
`running`, `succeeded`, or `failed`; successful responses include
the temporary file metadata and relative download URL. Delivery state is kept
in the source request's internal delivery directory and is removed with the
normal request cleanup.

## Per-request Environment and Model

To configure uv without changing requests or skills, set
`UV_PROJECT_ENVIRONMENT` in the worker's startup environment. Docker mode
forwards it to the container; use a writable container path such as
`/workspace/.venv`. Native mode inherits it from the worker environment.
This does not bypass skill resource validation: existing virtual environments
with external symlinks must still be kept outside the skill package.

`VIRTUAL_ENV` follows the same forwarding rule: for example, set
`export VIRTUAL_ENV=/opt/.venv` before starting the worker. A request's
`environment` value takes precedence over the worker's startup value.

`skill2api_generate` accepts an optional `environment` object of environment
variable names to values. Its values are passed only to the Codex subprocess;
they are never saved in `status.json` or returned by `skill2api_status`.
Values are redacted from the worker-managed stdout and stderr logs. The caller
must provide any required variables again on every `skill2api_resume` request,
because the worker does not persist them.

`model` is an optional string on `skill2api_generate`. The worker passes it to
`codex exec --model`, stores it with the task, includes it in status responses,
and uses the same model for every resume. `skill2api_resume` does not accept a
model override.

## Docker Codex Runner

Set `SKILL2API_CODEX_DOCKER=true` to run Codex in a one-shot Docker container
instead of invoking the worker host's `codex` binary. The default image is
`lupino/sandbox-runner:latest`; override it with
`SKILL2API_CODEX_DOCKER_IMAGE`. `SKILL2API_CODEX_DOCKER_BIN` selects the Docker
CLI binary and defaults to `docker`.

The worker mounts the task output directory at `/workspace` and a private,
per-request Codex home at `/home/ubuntu`. Docker runs as the host UID/GID so
Codex can write that bind mount. The home persists across `skill2api_resume`
calls and is not included in the task's `files` response. The image startup
script executes `codex exec ...`; Codex runs in the container with
`--sandbox danger-full-access`; do not mount the Docker socket into this
runner. Each container is named `skill2api-<request_id>` and uses Docker's
`--rm` cleanup. `skill2api_terminate` force-removes that named container after
cancelling the worker process. The prefix keeps Docker names valid when a
request ID starts with `.`, `_`, or `-`.

`/workspace` is the container name for the submitted task `output_dir`, not a
second output location. Write every task material and final deliverable below
the current working directory (`/workspace` in Docker); `skill2api_status`
rebuilds `files` from that same host directory on every poll. `status.json` is
worker metadata and must not be used as an artifact destination.

Only selected skill packages are also mounted, read-only, at
`/skill2api/skills/<skill_name>`, outside the task output mount. This avoids
Docker creating root-owned mount target directories in the task output on the
host. A multi-skill request uses an ordered,
comma-separated `skill_name`, for example `"hypit,imagegen"`; Codex receives
each selected `SKILL.md` in that order and a mapping to its package path.
These namespaced mounts keep same-named resource directories such as
`references/` independent. The worker does not mount the parent `skills/`
directory or unselected packages. Existing single-skill requests remain valid.

Before every Docker invocation, the worker writes the following
provider configuration to the task's private
`/home/ubuntu/.codex/config.toml`:

```toml
sandbox_mode = "danger-full-access"
model_provider = "huabot"
model = "gpt-6-luna"

[model_providers.huabot]
name = "Huabot API"
base_url = "https://api.huabot.com/v1"
wire_api = "responses"
env_key = "OPENAI_API_KEY"
supports_websockets = false

[projects."/workspace"]
trust_level = "trusted"
```

Docker runs use the Docker default network so this provider is reachable. A
request `model` remains an explicit Codex command-line override of this
configuration default.

Optionally set `SKILL2API_CODEX_DOCKER_OPT_DIR` to an existing host directory
of externally managed tools. When Docker mode is enabled, the worker mounts it
read-only at `/opt` and adds `/opt/bin` ahead of the standard container paths.
The Docker UID/GID must be able to read and execute every required directory
and executable. Leave this variable unset to retain the default mounts and
container `PATH`.

Pass `OPENAI_API_KEY` in the request `environment` object on every generation
and resume. This request value takes precedence. When omitted, the worker's
`OPENAI_API_KEY` environment variable is used as a deployment-level fallback.
Neither source is persisted or returned. `SANDBOX_AI_KEY` is no longer used;
rename it to `OPENAI_API_KEY` in deployments and caller workloads.

`OPENAI_BASE_URL` selects the model API endpoint for generation and resume.
A non-empty request `environment.OPENAI_BASE_URL` takes precedence over the
worker environment variable; blank or omitted values fall back to the worker
value, then to `https://api.huabot.com/v1`. The effective URL is passed to skill
processes and written as the Docker Codex provider's `base_url` before each run.
The TOML example above shows the default URL. Periodic temporary deliveries use
`SKILL2API_UPLOAD_BASE_URL` and require `environment.OPENAI_API_KEY` in the
upload request.

## Codex Execution Timeout

`SKILL2API_CODEX_TIMEOUT_SECONDS` bounds each Codex execution, including an
execution resumed after an interactive prompt. It defaults to 21600 seconds
(6 hours), which accommodates long-running video-generation skills. Set it to
a larger positive number for a longer limit. Zero and negative values are invalid.

Set `SKILL2API_DEBUG=true` to disable privacy redaction in worker-managed Codex
logs and status log tails. It is read when the worker starts and defaults to
`false`.

## Direct Provider Network

Set `SKILL2API_CODEX_NO_PROXY=true` when Codex skills must reach providers
directly. The worker then removes `http_proxy`, `https_proxy`, `all_proxy`, and
`no_proxy` from the Codex subprocess environment. The default is `false`.

Native Codex runs always receive the `workspace-write` network-access setting.
Docker Codex runs always use the Docker default network for the configured
Sandbox Runner provider. Outbound network access is not configurable.

## Terminate a Job

Terminate a queued, running, or waiting-for-input task with the same request ID:

```bash
periodic run skill2api_terminate:node-a request-1 --timeout 30
```

The response is terminal and the task can no longer be resumed:

```json
{"request_id":"request-1","status":"terminated","error":"terminated by user"}
```

For a running task, the worker cancels the Codex process. Generated files are
kept; termination only updates the task state.

## Cleanup Expired Tasks

On creation and resume, Skill2API schedules a Periodic cleanup job for
24 hours later. Its name is the request ID. It carries no task payload.
If scheduling fails, the worker logs the failure and continues. Existing
HTTP tasks without a scheduled job can be submitted individually:

```bash
periodic submit skill2api_cleanup:node-a request-1
```

It deletes `succeeded`, `failed`, and `terminated` tasks, including
`status.json`, logs, generated files, and the private per-request Codex home
containing the resumable session. These tasks must have a valid `finished_at`.
If less than 24 hours have passed since completion, the job reschedules for
the remaining time rounded up to whole seconds. Uploads and downloads leave
`finished_at` intact. For every nonterminal state, including drafts, interrupted
tasks and tasks waiting for input, the job calls `SchedLater(86400)` and checks
again one day later. There is no age limit for nonterminal tasks.

Cleanup requires a dedicated output directory, `<request_id>/workspace` for
HTTP or `<request_id>` for Periodic. Custom directories are skipped to protect
data. The response contains the `request_id` and a status of `deleted`,
`not_due`, `deferred`, `skipped`, `not_found`, or `failed`.

## Interactive Protocol

When a skill needs user information, it must end its response with these two
lines. The first line must match exactly, and the second line must be JSON:

```text
SKILL2API_INPUT_REQUIRED
{"question":"Choose an API version","options":["v1","v2"]}
```

`options` is optional. The status response includes the question and options:

```json
{
  "request_id": "request-1",
  "status": "waiting_for_input",
  "phase": "clarification",
  "question": "Choose an API version",
  "options": ["v1", "v2"]
}
```

The caller can render `options` as buttons or a select control, then submit the
selected value. The same `skill2api_resume` endpoint also restores an
`interrupted` request after a worker restart.

```bash
periodic run skill2api_resume:node-a request-1 \
  --workload '{"request_id":"request-1","answer":"v2","environment":{"OPENAI_API_KEY":"provider-key-for-this-request"}}' \
  --timeout 30
```

To continue an interrupted task without adding instructions, omit both `answer`
and `instruction`:

```bash
periodic run skill2api_resume:node-a request-1 --timeout 30
```

To continue an interrupted or completed task with a follow-up instruction that
may add or modify files in the existing output directory, send `instruction`
instead. A completed task requires a non-empty instruction:

```bash
periodic run skill2api_resume:node-a request-1 \
  --workload '{"request_id":"request-1","instruction":"Add error handling and update README."}' \
  --timeout 30
```

Resume returns immediately with `running`; continue polling:

```json
{"request_id":"request-1","status":"running"}
```

A job can enter `waiting_for_input` more than once. Use the same
`skill2api_resume` function for each question. The internal Codex session ID is
persisted but is never returned by the status function.

Skills must use this exact two-line marker when a zero-exit execution still
requires caller action before the requested deliverable can be produced:

```text
SKILL2API_INPUT_REQUIRED
{"question":"Provide the missing source video","options":["submit source video"]}
```

This returns `waiting_for_input`; ordinary natural-language statements about a
missing credential, source, approval, or decision do not change a successful
Codex process exit into a non-terminal task state.

## Skill Authoring Guidance

- Use stable, short values in `options`.
- Make the question specific enough to display directly to a user.
- Do not guess when an answer is required, and do not write files that depend on
  the answer before pausing.
- The answer is passed as a string in `answer`. For multiple fields, pass a JSON
  string and let the skill validate and parse it.
- Ordinary text does not pause a job. The exact marker and valid JSON are
  required.

## Restart, Duplicate, and Failure Handling

- A `waiting_for_input` job survives a worker restart and can be resumed.
  Answering without a saved session marks that job failed.
- Periodic uses plain Codex output. HTTP uses JSON events for public progress.
  For Docker, a saved session without a usage summary (`tokens used` or JSON
  `turn.completed.usage`) stays interrupted on initial exit or a successful
  but incomplete resume. A valid clarification takes priority. A resume
  command that exits with an error fails the task.
- A running job with a saved Codex session is marked `interrupted` after a
  worker restart and can be resumed through `skill2api_resume`. A job whose
  session ID was not yet saved is marked `failed` with `worker interrupted`.
- `skill2api_resume` requires `answer` for `waiting_for_input`; for
  `interrupted`, `failed`, and `terminated`, `instruction` is optional. A
  `succeeded` task can be resumed only with a non-empty `instruction`. Do not
  provide both fields in one request. Duplicate resume requests return a
  conflict. Any resumed task requires a saved Codex session ID.
- The backend currently does not enforce that `answer` belongs to `options`.
  The caller should constrain the UI selection, and the skill should validate
  the answer after resuming.
- Status is stored at
  `SKILL2API_OUTPUT_ROOT/<request_id>/status.json`. Generated files, the status
  file, and `stdout.log`/`stderr.log` are kept in the job's `output_dir`.
- A resumed task appends to its existing log files. A new generation or a
  `force` rerun truncates them before Codex starts. A failed or terminated task
  without a saved session ID cannot be resumed and needs a deliberate `force`
  rerun. If Codex cannot restore a saved session, the task becomes `failed`;
  generated files and logs remain for inspection.
- Native and Docker Codex runs both use a private per-request home under
  `SKILL2API_OUTPUT_ROOT/.skill2api-codex/<request_id>/home`. It retains the
  Codex session until cleanup and is never exposed through task status.
