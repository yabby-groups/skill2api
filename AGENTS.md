# AGENTS.md

## Scope

These instructions apply to the standalone Go worker in
`tools/skill2api`. It runs Codex skills asynchronously through BYOK HTTP and
persists job state under the configured output root.

## Repository Layout

- `main.go`, `config.go` configure and start HTTP in this process.
- `http.go`, `http_files.go`, `fetch.go` handle HTTP.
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
does not prove that the HTTP worker, the installed Codex CLI, or a generated skill
works end to end.

## Configuration

Require `SKILL2API_OUTPUT_ROOT`, `SKILL2API_BYOK_PRIVATE_KEY_FILE` and a stable
`SKILL2API_HTTP_API_KEY` of at least 32 characters. See `DEPLOY.md` for setup.

Optional settings include:

- `SKILL2API_SKILLS_DIR` (defaults to `skills`)
- `SKILL2API_CODEX_BIN` (defaults to `codex`)
- `SKILL2API_CODEX_DOCKER_OPT_DIR` (optional host directory mounted read-only at container `/opt` in Docker mode; `/opt/bin` is added to `PATH`)
- `SKILL2API_CODEX_TIMEOUT_SECONDS` (21600 seconds by default, must be positive)
- `SKILL2API_MAX_OUTPUT_BYTES` (defaults to 65536)
- `SKILL2API_DEBUG` must remain false.

Do not commit credentials, private keys, `.env` files, generated
output, or the compiled `skill2api` binary.

## HTTP and shared service invariants

- Use net/http in this Go process. No gateway, bridges, external file relay,
  database or message broker. Keep skill-specific processing in skills.
- Bind `SKILL2API_HTTP_ADDR` to loopback by default. Authenticate every route.
  Require encrypted user API keys for tasks. Limit the worker Bearer secret
  to health and skill checks. Keep worker secrets out of subprocesses, logs
  and source control.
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
- Restore local cleanup timers after restart. Retain terminal tasks for
  24 hours from completion and recheck nonterminal tasks a day later.
  Guard active transfers and executions from cleanup and
  retain explicit idle deletion. Callers archive permanent results.
- For changes to these contracts, update README and focused Go tests. Exercise
  real HTTP streaming before exit, reconnect, interaction, termination, recovery,
  direct and signed-URL input, large file boundaries, downloads and encrypted
  task access as relevant. Report real checks separately from fixtures
  and unverified dependencies. Keep test data, credentials and binaries out of Git.

## HTTP Contract

Follow `INTEGRATION.md`. Discover the worker and public key through Myna.
The worker generates the request ID. Use the same user key with fresh
encryption for each request.

Poll until `succeeded`, `failed`, or `waiting_for_input`. Do not infer a
percentage while a job is `running`; the worker exposes state and timestamps,
not fabricated progress.

Interactive skills must end Codex output with exactly:

```text
SKILL2API_INPUT_REQUIRED
{"question":"...","options":["..."]}
```

Resume with the same request ID and continue polling. The internal Codex
session ID is stored privately and is never returned to clients.

## State and Safety Invariants

- Status is stored at `SKILL2API_OUTPUT_ROOT/<request-id>/status.json`.
- Writes use a temporary file followed by rename; preserve this atomic update
  behavior.
- Reject duplicate IDs and prevent concurrent execution of a task.
- Recover running jobs with sessions as `interrupted`. Without a session
  mark them `failed` with `worker interrupted`.
- Keep path traversal checks and output-root containment checks intact.
- Native Codex uses `codex exec --json --sandbox workspace-write --cd
  <output-dir> --skip-git-repo-check ...`. Preserve Docker isolation and do not reintroduce obsolete flags such as
  `--full-auto`.
- Keep prompts and answers out of logs by default. Log lifecycle events and
  useful error context without leaking secrets.
- Keep public status responses free of `session_id`.
- Redact private log content and never expose credentials.

## End-to-End Verification

When changing the HTTP or Codex execution path, use the existing shell
environment and run a real HTTP request, then poll the task as described
in `INTEGRATION.md`. Inspect the terminal
`status.json`, generated file list, and relevant artifact contents. A socket
permission failure from a restricted sandbox is an environment limitation;
rerun with authorized connectivity before diagnosing application behavior.

Update `README.md` when changing the public workload schema, status states,
interactive marker, environment variables, or command examples. Keep changes
focused and preserve unrelated working-tree files and generated artifacts.
