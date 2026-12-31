# Skill2API 在 qcloud 上的部署

2026-12-31 已核对线上 Worker 的版本标记为 `646e4bf`，运行目录为
`~/skill2api`，使用 `screen` 会话 `skill2api` 和现有的 `start.sh`。
Worker 健康检查和 Myna 公钥接口均返回 200，发现接口发布的 IP、端口和公钥与 Worker 一致。

客户端通过 HTTPS 向 Myna 获取地址和公钥，随后直接访问 Worker 的 IP 和 TCP 18080。
HTTP 模式无需 `periodicd`、`PERIODIC_*`、节点 ID 或节点注册。RSA 只保护 API Key，
文件、提示词和结果仍通过明文 HTTP 传输。安全组应限制客户端来源 IP。

## 日常升级

在本地 Skill2API 仓库根目录（Myna 工作区下的 `tools/skill2api`）执行。
使用 Go 1.25.4 或更新版本构建 Linux amd64 包。先上传为临时文件，避免被启动脚本提前解压。

```bash
pkg=$(mktemp -d) &&
go test ./... &&
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$pkg/skill2api" . &&
gzip "$pkg/skill2api" &&
scp "$pkg/skill2api.gz" qcloud:skill2api/skill2api.next.gz
```

登录服务器，检查压缩包和正在执行的任务。等待执行和传输结束，再进入已有会话。

```bash
ssh qcloud
cd ~/skill2api
gzip -t skill2api.next.gz
jq -r 'select(.transferring or .status == "running" or .status == "queued") | .request_id' output/*/status.json
screen -r skill2api
```

在会话内按 `Ctrl+C` 停止旧进程。保留 `.env`、`worker.pem`、`output/` 和 `skills/`。
现有 `start.sh` 会加载 `.env`，自动解压 `skill2api.gz` 并运行 `strip`。
先移走旧二进制，避免 `gunzip` 因同名文件而跳过更新。

```bash
cd ~/skill2api
gzip -t skill2api.next.gz &&
chmod 755 skill2api.next.gz &&
mv skill2api skill2api.bak &&
mv skill2api.next.gz skill2api.gz &&
./start.sh
```

按 `Ctrl+A` 再按 `D` 退出会话并保持运行。升级后执行下方验证。地址和公钥未变时无需更新 Myna。

**回滚**时先停止新进程，将残留的 `skill2api.gz` 移走，再执行
`cp -p skill2api.bak skill2api && ./start.sh`。同一输出目录只运行一个 Worker。

## 首次部署

在 qcloud 准备 Docker、运行镜像、OpenSSL、jq、screen 和 binutils。
先执行 `mkdir -p ~/skill2api`，再上传程序，并在该目录放置技能 `skills/<名称>/SKILL.md` 和启动脚本。
安装上面的压缩包时直接将 `skill2api.next.gz` 改名为 `skill2api.gz` 并赋予 755 权限。
现有机器跳过密钥初始化。

```bash
cd ~/skill2api
umask 077
test -e worker.pem || openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -out worker.pem
test -e .env || printf 'export SKILL2API_HTTP_API_KEY=%s\n' "$(openssl rand -hex 32)" > .env
chmod 600 worker.pem .env
```

在 `.env` 中保留固定的 `SKILL2API_HTTP_API_KEY`（至少 32 个随机字符），用来校验任务归属和管理健康检查。
更换它会导致已有任务无法访问。用户自己的模型 API Key 由客户端提供。其余配置如下，镜像按服务器实际安装版本填写。

```bash
export SKILL2API_MODE=http
export SKILL2API_BYOK=true
export SKILL2API_BYOK_PRIVATE_KEY_FILE="$PWD/worker.pem"
export SKILL2API_HTTP_ADDR=0.0.0.0:18080
export SKILL2API_OUTPUT_ROOT="$PWD/output"
export SKILL2API_SKILLS_DIR="$PWD/skills"
export SKILL2API_CODEX_DOCKER=true
export SKILL2API_CODEX_DOCKER_IMAGE=lupino/sandbox-runner:latest
export SKILL2API_CODEX_TIMEOUT_SECONDS=21600
export OPENAI_BASE_URL=https://api.huabot.com/v1
```

`start.sh` 是服务器本地脚本。新机器缺少该文件时，可用以下内容创建并执行 `chmod 755 start.sh`。

```bash
#!/usr/bin/env bash
set -e
cd "$(dirname "$0")"
source .env
if [ -f skill2api.gz ]; then
  gunzip skill2api.gz
  strip -s skill2api
fi
exec ./skill2api
```

首次启动时执行 `screen -S skill2api`，在会话中执行 `cd ~/skill2api && ./start.sh`。

## Myna 公钥发布

Myna 需包含提交 `ec9d143` 提供的发现接口。在 Worker 目录中将示例 IP 替换成客户端可达的实际 IP，
生成单行 JSON。只发布公钥，私钥留在 Worker。

```bash
openssl pkey -in worker.pem -pubout |
  jq -cRs --arg url 'http://192.0.2.1:18080' '{($url): .}'
```

把整行 JSON 作为 Myna 服务环境变量 `SKILL2API_PUBLIC_KEYS` 的值，重启 Myna 使配置生效。
仅配置一个地址，末尾不加斜杠。客户端无需配置 Worker IP 或复制公钥。

## 验证

在 qcloud 的 `~/skill2api` 目录执行。健康检查只向本机发送管理凭据。
检查发现接口返回的地址，并将两次输出的公钥摘要进行比对。

```bash
source .env
printf 'Authorization: Bearer %s\n' "$SKILL2API_HTTP_API_KEY" |
  curl -fsS -H @- http://127.0.0.1:18080/health
discovery=$(curl -fsS https://huabot.com/api/skill2api/public-key/)
printf '%s' "$discovery" | jq -er '.worker'
printf '%s' "$discovery" | jq -ejr '.public_key' | sha256sum
openssl pkey -in worker.pem -pubout | sha256sum
```

Worker 在本地为每个 HTTP 任务安排延时清理，重启后从任务状态恢复。
尚未结束的任务延后 24 小时再检查，已结束的任务从最后一次完成时间起保留 24 小时。
手动删除和续跑规则见 [README](README.md#cleanup-expired-tasks)。
