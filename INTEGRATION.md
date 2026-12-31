# Skill2API 应用接入指南

应用只需知道 Myna 地址 `https://huabot.com`，并在运行时向用户获取模型 API Key。
应用先从 Myna 获取 Worker 地址和公钥，再直连 Worker 创建任务、传文件、获取结果。
客户端无需预设 Worker IP 或复制公钥。

**首次联调建议先列出技能。** 这一步能验证地址、公钥、网络和模型 API Key，不会启动模型任务。
执行技能和续跑可能产生费用。

## 用 Python 跑通一次任务

使用 Python 3.10+，将 [test_skill2api_http.py](test_skill2api_http.py) 放在示例脚本同一目录。
示例直接复用其中的 `WorkerKey` 和 `DirectTask`。安装依赖后，把下面的 Python 代码保存为 `example.py`。

```bash
python3 -m pip install cryptography
python3 example.py
```

直接运行只列出可用技能。要执行任务，准备 `source.txt`，选择支持文本处理的技能，
运行 `python3 example.py 技能名`。示例会提示输入用户自己的 Key，按提示处理追问，
并将结果保存为本地 `result.txt`。可按实际技能修改提示词和结果路径。

```python
import getpass
import json
import shutil
import sys
from pathlib import Path
from urllib.request import Request

from test_skill2api_http import DirectTask, OPENER, WorkerKey

auth = WorkerKey(getpass.getpass("Model API key: "))
req = Request(auth.endpoint + "/v1/skills")
req.add_unredirected_header("Authorization", auth.authorization("GET", req.selector))
with OPENER.open(req, timeout=20) as response:
    skills = json.load(response)["data"]
print("Skills:", skills)
if len(sys.argv) == 1:
    sys.exit(0)
if sys.argv[1] not in skills or not Path("source.txt").is_file():
    sys.exit("Select an installed skill and provide source.txt")

task = DirectTask(auth)
task.api(create=True, skill_name=sys.argv[1], model="gpt-5.4", auto_start=False,
         prompt="Read inputs/source.txt and save a summary to outputs/result.txt.")
print("request_id:", task.request_id, flush=True)
task.upload(Path("source.txt"), "source.txt")
task.api("/start")
state = task.wait(timeout=21600, retry=2)
if state["status"] != "succeeded":
    sys.exit(f"{state['status']}: {state.get('error', '')}")

files = task.api("/files")
result = next((f for f in files if f["path"] == "outputs/result.txt"), None)
if result is None:
    sys.exit(f"Check the actual output paths: {[f['path'] for f in files]}")
with task.open("/files/outputs/result.txt") as src, Path("result.txt").open("xb") as dst:
    shutil.copyfileobj(src, dst)
    if dst.tell() != result["size"]:
        sys.exit("Incomplete download")
```

请把示例中的 `gpt-5.4` 替换为用户可用的模型。示例不覆盖已有文件，也不自动删除远端任务。保存 `task.request_id`，下次用同一用户的 Key
重新构造 `auth`，再用 `DirectTask(auth, request_id=已保存的任务ID)` 接回任务。
调用 `task.api()` 查询状态，确认结果已归档后可调用 `task.delete()`。
`task.wait()` 会在终端交互并打印事件，图形界面应自行展示问题、收集回答和处理事件。

## 其他语言如何实现认证

### 1. 获取地址与公钥

```bash
curl -fsS https://huabot.com/api/skill2api/public-key/
```

请求不带参数、Key 或任务数据。响应直接包含两个字段，下面的 IP 和 PEM 仅为格式示例。

```json
{"worker":"http://192.0.2.1:18080","public_key":"-----BEGIN PUBLIC KEY-----\n...\n-----END PUBLIC KEY-----\n"}
```

只信任通过 HTTPS 验证的 Myna 返回值。校验 `worker` 是没有用户名、密码、路径、查询和片段的
HTTP(S) 地址，`public_key` 是至少 3072 位的 RSA 公钥。后续所有路径均拼在 `worker` 后。
不要把认证头转发到重定向地址。

### 2. 每次访问 Worker 都生成新的认证头

```text
Authorization: Skill2API-Key <timestamp>.<ciphertext>
```

1. `timestamp` 取当前 Unix 时间的整数秒。客户端与 Worker 的时钟偏差不能超过 60 秒。
2. 先生成实际发送的 URL。取其中已转义的路径和完整查询串作为 `target`，保留开头的 `/`、查询参数顺序和原始转义，不含协议、主机和端口。
3. 用 UTF-8 编码 `skill2api-v1\n{timestamp}\n{METHOD}\n{target}` 作为 OAEP 的 label。方法大写，三个分隔符为真实 LF，末尾无换行。
4. 用 RSA-OAEP 加密原始模型 API Key，摘要和 MGF1 都使用 SHA-256。Key 只允许 ASCII 字节 33–126，3072 位公钥最多加密 318 字节。
5. 将密文编码为 Base64URL，去掉末尾的 `=`，用英文句点连接时间戳和密文。每次重试、续传和事件重连都重新加密。即使是同一秒，密文也不能复用。

例如下载中文文件时，下面四行就是 label 内容。文件路径按段编码，目录之间保留 `/`。

```text
skill2api-v1
1800000000
GET
/v1/tasks/byok-example/files/outputs/%E6%8A%A5%E5%91%8A.pdf?inline=1
```

**安全边界**：客户端不使用服务端的 `SKILL2API_HTTP_API_KEY`。用户 Key 只放进加密认证头，
不写入 URL、提示词、任务 JSON 或日志。Worker 会在内存中解密，再向配置的模型服务发起请求。
若 Worker 使用 HTTP，文件、提示词、请求体和结果均可能被读取或篡改。敏感业务应使用受信网络或 HTTPS。
HTTPS 网页直连 HTTP Worker 还会受到浏览器混合内容和跨域限制。示例适用于能直接访问 Worker 的原生客户端或应用后端。

## 任务接口

Worker 的 JSON 成功响应使用 `{"data": ...}`，错误响应使用 `{"error":{"code":409,"message":"..."}}`。
创建和控制接口返回 202 表示已受理，应用还要检查 `data.status`。下表中的 `{id}` 是创建响应中的 `data.request_id`。

| 请求 | 用途 |
| --- | --- |
| `GET /v1/skills` | 返回可用技能名称数组 |
| `POST /v1/tasks` | 创建任务。必填 `skill_name` 和 `prompt`，可选 `model`、`auto_start`、`files`。省略 `request_id` |
| `GET /v1/tasks` | 列出当前 Key 拥有的任务，可用于找回 ID |
| `GET /v1/tasks/{id}` | 查询 `status`、`question`、`options`、`has_session`、传输进度状态和错误 |
| `POST /v1/tasks/{id}/files` | 上传 multipart 文件，201 返回已保存的输入路径数组 |
| `POST /v1/tasks/{id}/files/fetch` | 提交远程文件列表，异步拉取，完成后需单独启动 |
| `POST /v1/tasks/{id}/start` | 发送 `{}` 启动已准备好的草稿 |
| `GET /v1/tasks/{id}/events` | 通过 SSE 获取实时事件 |
| `GET /v1/tasks/{id}/logs` | 获取公开事件历史，格式为 NDJSON，每行一个对象 |
| `POST /v1/tasks/{id}/messages` | 发送 `{"instruction":"补充一份英文摘要"}`。运行中的任务在轮次边界处理 |
| `POST /v1/tasks/{id}/resume` | 回答问题或续跑，见下方状态表 |
| `GET /v1/tasks/{id}/files` | 获取文件列表，包含 `path`、`size`、`modified_at` 和 `download_url` |
| `GET` 或 `HEAD` 加文件的 `download_url` | 拼接 Worker 地址，使用新认证头。GET 返回文件内容，支持 Range |
| `POST /v1/tasks/{id}/terminate` | 发送 `{}` 终止任务，保留已有文件 |
| `DELETE /v1/tasks/{id}` | 永久删除空闲任务及工作区、日志和会话，成功返回 `{"data":{"status":"deleted"}}` |

### 创建和上传

```json
{"skill_name":"demo","prompt":"Read inputs/source.txt and save a summary to outputs/result.txt.","auto_start":false}
```

将 `demo` 换成 `GET /v1/skills` 返回的名称。创建响应节选如下。

```json
{"data":{"request_id":"byok-example","status":"created","transferring":false,"transfer_error":""}}
```

- 本地文件先以 `auto_start:false` 创建草稿，再用 `multipart/form-data` 上传，例如字段 `file`、文件名 `source.txt`。提示词里用 `inputs/source.txt`，上传成功再调用 `/start`。
- 无需上传时可直接设 `auto_start:true`。如有远程输入，可在创建时添加 `"files":[{"name":"source.txt","url":"https://example.com/source.txt"}]`。启用自动启动后，Worker 等所有文件就绪才开始执行。
- JSON 请求上限 2 MiB，单文件最大 1 GiB。重名输入不覆盖。批量传输失败时已完成的文件仍保留，检查 `transferring` 和 `transfer_error`，只重传缺失文件。
- 下载时优先查找 `outputs/` 下的目标产物。直接使用返回的相对 `download_url`，不要重复编码。保存前核对字节数。

### 状态和恢复

| `status` | 应用下一步 |
| --- | --- |
| `created` | 等待上传或拉取完成，检查传输错误，再按需启动 |
| `queued`、`running` | 轮询任务详情或订阅事件，不要重复创建 |
| `waiting_for_input` | 展示 `question` 和 `options`，向 `/resume` 提交 `{"answer":"用户回答"}` |
| `succeeded` | 下载结果。继续原会话时向 `/resume` 提交 `{"instruction":"补充说明"}` |
| `interrupted`、`failed`、`terminated` | 查看 `error`。有已保存会话可向 `/resume` 提交 `{}` 或新指令。需新会话时向 `/start` 提交 `{"restart":true}`，复用原工作区 |

`answer` 和 `instruction` 不能同时发送。所有后续操作必须使用创建时的同一个用户 Key。
应用超时或关闭事件流不会终止任务。重连 `/events` 时用新认证头并传
`Last-Event-ID: 123`，其中 123 替换成最后处理的事件 ID。事件 ID 递增但不保证连续。
SSE 会跨轮次保持连接，收到状态事件后应查询任务详情，不要等待连接关闭来判断完成。

```text
id: 123
event: output
data: {"id":123,"type":"output","at":"2026-12-31T12:00:00Z","data":{"text":"Processing input"}}
```

成功、失败或终止的任务从最后一次结束起保留 24 小时。查询、上传和下载不会续期。
未完成的任务每隔 24 小时重新检查，等待输入和中断的任务不会因闲置而过期。
应用可在确认本地结果完整后主动删除任务。

## 常见错误

| HTTP 状态 | 处理建议 |
| --- | --- |
| 400 | 检查必填字段、技能名、JSON 格式，以及是否误传了 `request_id` |
| 401、403 | 检查模型 Key、时间戳、OAEP label 和实际请求路径。公钥变更时重新发现 Worker 并重新加密 |
| 404 | 核对 Worker、任务 ID、文件路径和原用户 Key。其他 Key 访问该任务也返回 404 |
| 409 | 检查执行或传输是否仍在进行、输入是否重名、会话是否可恢复 |
| 413、507 | 单文件超限或 Worker 磁盘空间不足 |
| 429 | 降低并发，退避后使用新密文重试 |
| 502、503 | 检查模型服务可用性或 Myna 的 Worker 公钥配置 |

创建请求超时后，先用同一 Key 查询任务列表核对已有任务。直接重发创建请求可能产生重复任务和费用。
