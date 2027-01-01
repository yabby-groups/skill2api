# Skill2API

Skill2API runs Codex skills asynchronously. Applications discover the worker
address and RSA public key through Myna over HTTPS. All task requests, files
and events go directly between the application and the worker.

- [应用接入指南](INTEGRATION.md) covers discovery, encrypted API keys, a runnable
  Python example, HTTP endpoints, SSE reconnects and task recovery.
- [部署指南](DEPLOY.md) covers initial setup, upgrades and health checks.

## Run the worker

Use Go 1.25.4 or newer. Install Codex locally or configure Docker. Copy
[.env.example](.env.example) to a private `.env` file and fill in the required
settings. Keep the RSA private key and the randomly generated worker secret
stable across restarts. Publish the matching public key and reachable origin
through Myna.

```bash
go test ./...
go build -o skill2api .
source .env
./skill2api
```

Each task belongs to the user who presents the same model API key on each
request. The worker assigns the task ID and stores a task-specific ownership
tag. Keep `SKILL2API_HTTP_API_KEY` on the server. Its Bearer credential permits
health and skill checks only. Changing this secret invalidates existing task
ownership tags. RSA protects the model API key. Plain HTTP exposes prompts,
files and results to anyone who can observe the connection.

## Execution and files

Install each skill under `skills/<name>/SKILL.md`. Native execution uses a
private Codex home per task. With `SKILL2API_CODEX_DOCKER=true`, the worker
mounts the task workspace at `/workspace` and a private home at `/home/ubuntu`.
Only use trusted images and skills. Keep the Docker socket outside the runner.
The optional Docker host directory is mounted read-only at `/opt`.

Store metadata and logs outside the task workspace. Read uploads from
`inputs/`, put results in `outputs/` and keep intermediate files in `work/`.
Each input may be up to 1 GiB. For asynchronous URL inputs, restrict any
necessary internal access to exact origins in `SKILL2API_FETCH_ALLOWED_ORIGINS`.
Wait for transfers to finish before starting the task.

## Interactive protocol

The worker includes the clarification protocol in both initial and resumed prompts.
To request input, end the response with these two lines. The first line must
match exactly. The second is JSON with a question and optional choices.

```text
SKILL2API_INPUT_REQUIRED
{"question":"Choose the output format","options":["PDF","CSV"]}
```

The worker reports `waiting_for_input`. Send the answer to
`POST /v1/tasks/{id}/resume`. After success, the same endpoint accepts a
follow-up instruction. Both actions preserve the workspace and saved session.

## Cleanup Expired Tasks

Creation and resume schedule a local check 24 hours later. On startup the
worker restores timers from task status files and checks overdue tasks
immediately. A succeeded, failed or terminated task expires 24 hours after
its latest `finished_at`. Early checks reschedule for the remaining time,
rounded up to whole seconds. Uploads and downloads leave that timestamp intact.

Nonterminal tasks, including drafts, interrupted tasks and tasks waiting for
input, are checked again a day later with no age limit. Archive results before
expiry. The owner can delete an idle task with `DELETE /v1/tasks/{id}`. Deletion
cancels its timer and removes its workspace, status, logs and private Codex home.
