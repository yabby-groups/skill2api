# AGENTS.md

## Scope

These instructions apply to the standalone Go worker in
`tools/skill2api`. It runs Codex skills asynchronously through native HTTP and Periodic and
persists job state under the configured output root.

## Repository Layout

- `main.go`, `config.go` select and start transports in this process.
- `handlers.go` adapts Periodic. `http.go`, `http_files.go`, `fetch.go` handle HTTP.
- `service.go`, `store.go`, `execution.go`, `codex.go` share lifecycle and execution.
- `stream.go` filters Codex events. `events.go` stores and serves the public journal.
- `*_test.go` covers contracts and regression cases. Keep README examples current.
- `skills/<name>/SKILL.md`: skills available to the worker.
- `output/<request-id>/`: generated artifacts and `status.json`; treat these as
  runtime output, not source.

## Development Commands

Run these from this directory:

```bash
gofmt -w *.go
go test ./...
go build ./...
git diff --check
```

Use `go test ./...` for source-level verification. A passing build or unit test
does not prove that Periodic, the installed Codex CLI, or a generated skill
works end to end.

## Configuration

All modes require `SKILL2API_OUTPUT_ROOT`. Default `SKILL2API_MODE=periodic`
preserves Periodic. In `http`, skip all Periodic and temporary delivery setup.
In `both`, HTTP must remain available through Periodic connection failures.

Periodic settings:

- `PERIODIC_PORT`: Periodic endpoint.
- `SKILL2API_NODE_ID` selects the node for follow-up operations.

Optional settings include:

- `SKILL2API_SKILLS_DIR` (defaults to `skills`)
- `SKILL2API_CODEX_BIN` (defaults to `codex`)
- `SKILL2API_CODEX_DOCKER_OPT_DIR` (optional host directory mounted read-only at container `/opt` in Docker mode; `/opt/bin` is added to `PATH`)
- `SKILL2API_CODEX_TIMEOUT_SECONDS` (21600 seconds by default, 0 disables)
- `SKILL2API_MAX_OUTPUT_BYTES` (defaults to 65536)
- `SKILL2API_DEBUG` (defaults to `false`; startup-only debug logging with private data)
- `TASK_PREFIX`
- `PERIODIC_RSA_MODE`
- `PERIODIC_RSA_PRIVATE_KEY_PATH`
- `PERIODIC_RSA_PUBLIC_KEY_PATH`

Periodic RSA key paths are required unless plain mode (`RSA mode 0`) is explicitly
selected. Do not commit credentials, private keys, `.env` files, generated
output, or the compiled `skill2api` binary.

## HTTP and shared service invariants

- Use net/http in this Go process. No gateway, fake Periodic jobs, bridges,
  external file relay, database or message broker for HTTP. Both transports
  call the same lifecycle methods. Keep skill-specific processing in skills.
- Bind `SKILL2API_HTTP_ADDR` to loopback by default. Require the Bearer
  `SKILL2API_HTTP_API_KEY` for external access and authenticate every route
  when configured. Keep keys out of subprocesses, logs and source control.
- Preserve the documented health, skill, task, file, transfer, SSE, logs,
  messages, resume, terminate and delete contracts. Keep status writes atomic,
  enforce single ownership of a task and guard cancellation against stale runs.
- Read both process streams during execution. Use real `codex exec --json`
  events, including resume. Only publish filtered public message text, tool
  summaries, real progress and lifecycle events. Never expose hidden reasoning,
  raw diagnostics, secrets, signed queries or internal session IDs through HTTP,
  even in debug mode. Keep monotonic IDs, Last-Event-ID replay, heartbeats and
  independent readers. Client speed or disconnects must not control execution.
- Preserve the input marker, saved session and workspace across turns.
  Persist instructions before acknowledging them. Distinguish receipt,
  pending, applied and failed. Apply running-task messages at turn boundaries.
  Keep recovery with additional files, follow-up after success and explicit
  fresh-session restart. Never require token statistics or impose token limits.
- Keep HTTP metadata and private logs outside `workspace/{inputs,outputs,work}`.
  Stream multipart and asynchronous HTTP GET inputs through disk staging,
  including exactly 1 GiB per file. Clean interrupted writes. Never encode large
  inputs in JSON or prompts. Validate each redirect and dial only checked IPs.
  Internal services need exact `SKILL2API_FETCH_ALLOWED_ORIGINS`. Deny metadata.
- Serve regular files directly with metadata, UTF-8 names, HEAD, Range and
  safe preview types. Block traversal, links, other tasks and private files.
  Preserve existing Periodic binary and temporary delivery behavior.
- Honor `SKILL2API_RETENTION_SECONDS` without a Periodic server. Guard active
  transfers and executions from cleanup, allow extra time for human input and
  retain explicit idle deletion. Callers archive permanent results.
- For changes to these contracts, update README and focused Go tests. Exercise
  real HTTP streaming before exit, reconnect, interaction, termination, recovery,
  direct and signed-URL input, large file boundaries, downloads and the existing
  Periodic protocol as relevant. Report real checks separately from fixtures
  and unverified dependencies. Keep test data, credentials and binaries out of Git.

## Periodic Contract

Prefix all functions with `TASK_PREFIX` when configured. All except generation
use the suffix `:<node_id>`. Preserve file, delivery, termination and cleanup
functions alongside the core operations below.

- `skill2api_generate`: queue a new generation request.
- `skill2api_status`: read the current status; the workload may be omitted and
  the job name is used as the request identity.
- `skill2api_resume`: answer a pending interactive question.

Use `job.Name` as the canonical `request_id`. A payload request ID, when
provided, must match it. A valid generation request has a safe `request_id`, a
`skill_name` resolving to `<skills-dir>/<skill_name>/SKILL.md`, an output
directory inside `SKILL2API_OUTPUT_ROOT`, and a non-empty prompt.

The normal caller flow is:

```bash
periodic run skill2api_generate request-1 \
  --workload '{"request_id":"request-1","skill_name":"myna-health-check","output_dir":"request-1","prompt":"Generate the requested package.","force":false}' \
  --timeout 30
periodic run skill2api_status:node-a request-1 --timeout 30
```

Poll until `succeeded`, `failed`, or `waiting_for_input`. Do not infer a
percentage while a job is `running`; the worker exposes state and timestamps,
not fabricated progress.

Interactive skills must end Codex output with exactly:

```text
SKILL2API_INPUT_REQUIRED
{"question":"...","options":["..."]}
```

Resume with the same request ID and continue polling. The internal Codex
session ID is stored privately and is never returned by `skill2api_status`.

## State and Safety Invariants

- Status is stored at `SKILL2API_OUTPUT_ROOT/<request-id>/status.json`.
- Writes use a temporary file followed by rename; preserve this atomic update
  behavior.
- Duplicate queued or running IDs are rejected. `force` may replace a terminal
  request but must not interrupt active work.
- Recover running jobs with sessions as `interrupted`. Without a session
  mark them `failed` with `worker interrupted`.
- Keep path traversal checks and output-root containment checks intact.
- Native Codex uses `codex exec --json --sandbox workspace-write --cd
  <output-dir> --skip-git-repo-check ...`. Preserve Docker isolation and do not reintroduce obsolete flags such as
  `--full-auto`.
- Keep prompts and answers out of logs by default. Log lifecycle events and
  useful error context without leaking secrets.
- Keep public status responses free of `session_id`.
- When `SKILL2API_DEBUG=true`, worker-managed Codex logs and status log tails
  intentionally include private data; keep this mode limited to controlled
  environments. The public status schema still omits `session_id`.

## End-to-End Verification

When changing the Periodic or Codex execution path, use the existing shell
environment and run a real request with `periodic run`, then poll with
`periodic status` or `periodic run skill2api_status`. Inspect the terminal
`status.json`, generated file list, and relevant artifact contents. A socket
permission failure from a restricted sandbox is an environment limitation;
rerun with authorized connectivity before diagnosing application behavior.

Update `README.md` when changing the public workload schema, status states,
interactive marker, environment variables, or command examples. Keep changes
focused and preserve unrelated working-tree files and generated artifacts.
