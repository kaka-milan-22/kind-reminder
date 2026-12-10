# Kind Reminder

**单机自动化任务编排引擎。** 定时执行一组有序 Steps（Shell → Webhook → Notification），步骤结果可被后续步骤引用。API-first，无外部依赖。

---

## Quick Start

```bash
cp config.yaml.example config.yaml
# 至少设置 api_token
go run ./cmd/server
curl http://localhost:8080/health  # → ok
```

Docker：

```bash
mkdir -p data scripts
docker compose up -d --build
```

---

## 核心概念

```
Provider  = 发送凭证（Telegram bot token / SMTP / webhook host）
Channel   = 收件目标（chat_id / email / URL）+ 绑定 Provider
Job       = Cron 调度规则 + 有序 Steps
Step      = 单个执行单元（shell / webhook / notification）
Execution = 一次 Job 触发的完整运行记录
```

**执行模型**：每个 Step 串行执行，前一 Step 的输出可在后续 Step 的模板中引用。

---

## Step 类型

每个 Step 都包含以下通用字段：

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `step_id` | string | ✅ | — | Step 唯一标识，后续 Step 可通过 `(index .steps "step_id")` 引用本 Step 的结果 |
| `order_index` | int | ❌ | 0 | 执行顺序，从小到大依次执行；相同值按提交顺序执行 |
| `type` | string | ✅ | — | Step 类型：`shell` / `webhook` / `notification` |
| `timeout` | int | ❌ | 300 | 超时秒数，超时后强制终止该 Step |
| `retry` | int | ❌ | 1 | 最大执行次数（1 = 不重试），失败后按 2s → 5s → 10s 退避重试 |
| `continue_on_error` | bool | ❌ | true | 该 Step 失败后是否继续执行后续 Step |
| `config` | object | ✅ | — | Step 具体配置，内容因 `type` 而不同，见下方各类型说明 |

---

### shell

执行容器内脚本文件，适合备份、清理、数据处理等任务。

**config 字段：**

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `script` | string | ✅ | 脚本文件的绝对路径（容器内路径），直接作为可执行文件调用，不经过 shell 解释器 |

```json
{
  "step_id": "backup",
  "order_index": 1,
  "type": "shell",
  "timeout": 60,
  "retry": 3,
  "config": {
    "script": "/app/scripts/backup.sh"
  }
}
```

> - `exit_code != 0` → failed，`exit_code` 可在后续 Step 模板中通过 `(index .steps "backup").ExitCode` 引用
> - `stdout` / `stderr` 同样可在模板中引用，内容截断上限 8KB

---

### webhook

向外部 HTTP 服务发起请求，`body` 和 `headers` 均支持模板渲染。

**config 字段：**

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `url` | string | ✅ | — | 目标请求地址 |
| `method` | string | ❌ | `POST` | HTTP 方法，支持 `GET` `POST` `PUT` `PATCH` `DELETE` |
| `headers` | object | ❌ | — | 自定义请求头，key/value 均为字符串，value 支持模板渲染 |
| `body_template` | string | ❌ | — | 请求体内容，支持模板渲染；有内容时自动设置 `Content-Type: application/json` |

```json
{
  "step_id": "notify_api",
  "order_index": 2,
  "type": "webhook",
  "timeout": 10,
  "config": {
    "method": "POST",
    "url": "https://example.com/hook",
    "headers": { "X-Token": "abc" },
    "body_template": "{\"exit\": {{(index .steps \"backup\").ExitCode}}}"
  }
}
```

> - HTTP status `>= 400` → failed
> - 响应体（最多 8KB）会记录到该 Step 的 `stdout`，可供后续 Step 引用

---

### notification

通过已配置的 Channel 发送消息，消息标题和正文均支持模板渲染。

**config 字段：**

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `channels` | array | ✅ | Channel ID 列表（在 `/channels` 接口中创建），多个 Channel 同时发送 |
| `message_template` | string | ✅ | 消息正文，支持模板渲染，可引用前置 Step 结果和 `.now` 时间 |
| `title_template` | string | ❌ | 消息标题，支持模板渲染；不填时使用 Job 标题（adhoc 执行时为空） |

```json
{
  "step_id": "notify",
  "order_index": 3,
  "type": "notification",
  "config": {
    "channels": ["tg_ops"],
    "title_template": "备份报告 {{ .now.Format \"01-02\" }}",
    "message_template": "备份完成 ✅\nexit={{ (index .steps \"backup\").ExitCode }}\n{{ (index .steps \"backup\").Stdout }}"
  }
}
```

> - 任意一个 Channel 发送失败 → 该 Step 整体 failed
> - `title_template` 渲染结果优先于 Job 标题

---

## 模板语法

所有 `*_template` 字段使用 Go `text/template`。

**可用变量：**

| 变量 | 类型 | 说明 |
|------|------|------|
| `.job` | *Job | 当前 Job 对象（adhoc `/send` 时为 `nil`，模板需做 nil 判断） |
| `.steps` | map[string]StepResult | 已完成 Steps 的结果，按 `step_id` 索引 |
| `.now` | time.Time | 当前时间（受 Job/请求 timezone 影响） |

**`.job` 字段：**

| 字段 | 类型 | 说明 |
|------|------|------|
| `.job.ID` | string | Job ID |
| `.job.CronExpr` | string | Cron 表达式（5 字段） |
| `.job.Timezone` | string | IANA 时区 |
| `.job.Title` | string | Job 标题 |
| `.job.Enabled` | bool | 是否启用 |
| `.job.NextRunAt` | time.Time | 下一次计划运行时间 |
| `.job.LastRunAt` | time.Time | 上一次运行时间 |
| `.job.CreatedAt` | time.Time | 创建时间 |
| `.job.UpdatedAt` | time.Time | 最后更新时间 |

**StepResult 字段：**

| 字段 | 说明 |
|------|------|
| `.Status` | `"success"` 或 `"failed"` |
| `.ExitCode` | exit code（shell 用） |
| `.Stdout` | 标准输出（截断 8KB） |
| `.Stderr` | 标准错误（截断 8KB） |
| `.Error` | 系统级错误信息 |

**示例：**

```
backup exit={{ (index .steps "backup").ExitCode }}
stdout={{ (index .steps "backup").Stdout }}
time={{ .now.Format "2006-01-02 15:04:05" }}
```

渲染失败 → step status=failed，写入 error 字段，不 panic。

---

## API

所有端点（除 `/health`）需要：

```
Authorization: Bearer <api_token>
```

### Providers

```bash
# 创建 Telegram provider
curl -X POST http://localhost:8080/providers \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"id":"bot_ops","type":"telegram","config":{"bot_token":"111:AAA..."}}'

# 创建 Email provider
curl -X POST http://localhost:8080/providers \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"id":"smtp_ops","type":"email","config":{"host":"smtp.gmail.com","port":587,"user":"x@g.com","pass":"xxx","from":"x@g.com"}}'

# 列出
curl http://localhost:8080/providers -H "Authorization: Bearer xxx"

# 删除
curl -X DELETE http://localhost:8080/providers/bot_ops -H "Authorization: Bearer xxx"
```

### Channels

```bash
# Telegram channel
curl -X POST http://localhost:8080/channels \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"id":"tg_ops","type":"telegram","provider_id":"bot_ops","config":{"chat_id":"-1001234567890"}}'

# Email channel
curl -X POST http://localhost:8080/channels \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"id":"mail_ops","type":"email","provider_id":"smtp_ops","config":{"to":"ops@company.com"}}'

# 列出
curl http://localhost:8080/channels -H "Authorization: Bearer xxx"
```

### Jobs

```bash
# 创建 Job（shell → notification）
curl -X POST http://localhost:8080/jobs \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "cron": "0 2 * * *",
    "timezone": "Asia/Shanghai",
    "title": "每日备份",
    "enabled": true,
    "steps": [
      {
        "step_id": "backup",
        "order_index": 1,
        "type": "shell",
        "timeout": 60,
        "retry": 3,
        "config": { "script": "/app/scripts/backup.sh" }
      },
      {
        "step_id": "notify",
        "order_index": 2,
        "type": "notification",
        "config": {
          "channels": ["tg_ops"],
          "message_template": "备份完成\nexit={{ (index .steps \"backup\").ExitCode }}\n{{ (index .steps \"backup\").Stdout }}"
        }
      }
    ]
  }'

# 列出（仅 metadata）
curl http://localhost:8080/jobs -H "Authorization: Bearer xxx"

# 获取单个（含 steps）
curl http://localhost:8080/jobs/<id> -H "Authorization: Bearer xxx"

# 更新（steps 全量替换）
curl -X PATCH http://localhost:8080/jobs/<id> \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"enabled": false}'

# 删除
curl -X DELETE http://localhost:8080/jobs/<id> -H "Authorization: Bearer xxx"
```

**Cron 表达式（5 字段）：**

| 格式 | 含义 |
|------|------|
| `* * * * *` | 每分钟 |
| `0 9 * * 1-5` | 工作日 09:00 |
| `*/15 * * * *` | 每 15 分钟 |
| `0 2 * * *` | 每天 02:00 |

### Executions

```bash
# 列出执行历史（含每步详情）
curl "http://localhost:8080/executions?limit=50&offset=0&job_id=<id>" \
  -H "Authorization: Bearer xxx"

# 包含 /send 的即时执行
curl "http://localhost:8080/executions?include_adhoc=true" \
  -H "Authorization: Bearer xxx"
```

参数：`limit`（默认 50，最大 500）、`offset`、`job_id`、`include_adhoc`

Execution 记录新增字段（v3）：

| 字段 | 说明 |
|------|------|
| `trigger_type` | `cron` / `manual` / `adhoc` |
| `triggered_at` | 实际启动时间（cron 调度延迟 = `triggered_at − scheduled_at`） |
| `triggered_by` | `system`（cron）/ `api`（手动触发） |
| `scheduled_at` | Cron 计划时间（手动触发为 `null`） |

### POST /jobs/{id}/trigger（手动触发）

手动立即执行一个已有 Job，**不影响 Cron 调度**（`next_run_at` 保持不变）。

```bash
# 基本用法
curl -X POST http://localhost:8080/jobs/<job-id>/trigger \
  -H "Authorization: Bearer xxx"

# 同步等待执行完成（默认超时 30s）
curl -X POST "http://localhost:8080/jobs/<job-id>/trigger?wait=true&timeout=60" \
  -H "Authorization: Bearer xxx"

# 携带幂等键（防止重复触发）
curl -X POST http://localhost:8080/jobs/<job-id>/trigger \
  -H "Authorization: Bearer xxx" \
  -H "Idempotency-Key: my-unique-key-001"

# 覆盖 Step 配置参数（调试用）
curl -X POST http://localhost:8080/jobs/<job-id>/trigger \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "override": {
      "backup_step": { "script": "/tmp/test.sh" }
    }
  }'
```

**响应（异步，默认）：** HTTP 201
```json
{ "execution_id": "xxxxx", "status": "running", "trigger": "manual" }
```

**响应（`?wait=true`，执行完成）：** HTTP 200
```json
{ "execution_id": "xxxxx", "status": "success", "trigger": "manual" }
```

**响应（`?wait=true`，超时仍在运行）：** HTTP 202
```json
{ "execution_id": "xxxxx", "status": "running", "trigger": "manual" }
```

**响应（Job 正在运行，拒绝并发）：** HTTP 409
```json
{ "error": "job already running" }
```

| 参数 / Header | 说明 |
|---|---|
| `?wait=true` | 阻塞直到执行完成，最多等待 `timeout` 秒 |
| `?timeout=N` | 与 `wait=true` 配合，等待秒数（默认 30） |
| `Idempotency-Key` | 幂等键，相同 key 重复请求返回已有 execution |
| `override.{step_id}` | 覆盖指定 Step 的 config 字段（仅 config 合并，不可修改 type/order_index/step_id） |

#### 完整示例：按 Job ID 按需触发执行

以下演示从零开始的完整工作流：创建 Job → 获取 ID → 手动触发 → 查看结果。

**第一步：创建 Job（备份 + Telegram 通知）**

```bash
JOB_ID=$(curl -s -X POST http://localhost:8080/jobs \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "cron": "0 2 * * *",
    "timezone": "Asia/Shanghai",
    "title": "每日备份",
    "enabled": true,
    "steps": [
      {
        "step_id": "backup",
        "order_index": 1,
        "type": "shell",
        "timeout": 120,
        "retry": 2,
        "config": { "script": "/app/scripts/backup.sh" }
      },
      {
        "step_id": "notify",
        "order_index": 2,
        "type": "notification",
        "continue_on_error": true,
        "config": {
          "channels": ["tg_ops"],
          "title_template": "备份报告 {{ .now.Format \"01-02 15:04\" }}",
          "message_template": "状态：{{ (index .steps \"backup\").Status }}\nexit={{ (index .steps \"backup\").ExitCode }}\n{{ (index .steps \"backup\").Stdout }}"
        }
      }
    ]
  }' | jq -r '.id')

echo "Job ID: $JOB_ID"
```

**第二步：查询已有 Job 列表（获取 Job ID）**

```bash
# 列出所有 Job（不含 steps）
curl -s http://localhost:8080/jobs \
  -H "Authorization: Bearer xxx" | jq '[.[] | {id, title, enabled, next_run_at}]'

# 获取单个 Job 详情（含 steps）
curl -s "http://localhost:8080/jobs/$JOB_ID" \
  -H "Authorization: Bearer xxx" | jq '{id, title, steps: [.steps[] | {step_id, type}]}'
```

**第三步：立即触发执行（异步，默认）**

```bash
EXEC_ID=$(curl -s -X POST "http://localhost:8080/jobs/$JOB_ID/trigger" \
  -H "Authorization: Bearer xxx" | jq -r '.execution_id')

echo "Execution ID: $EXEC_ID"
# → HTTP 201: {"execution_id":"abc-123","status":"running","trigger":"manual"}
```

**第四步：同步触发，等待完成**

```bash
# ?wait=true 阻塞直到完成（最多等 60 秒）
curl -s -X POST "http://localhost:8080/jobs/$JOB_ID/trigger?wait=true&timeout=60" \
  -H "Authorization: Bearer xxx"
# → HTTP 200: {"execution_id":"abc-123","status":"success","trigger":"manual"}
# → HTTP 202: {"execution_id":"abc-123","status":"running","trigger":"manual"}  (超时仍在运行)
# → HTTP 409: {"error":"job already running"}  (已有一次在运行)
```

**第五步：携带幂等键（防止重复触发）**

```bash
# 同一个 Idempotency-Key 重复调用，返回同一个 execution（不会重跑）
curl -s -X POST "http://localhost:8080/jobs/$JOB_ID/trigger" \
  -H "Authorization: Bearer xxx" \
  -H "Idempotency-Key: deploy-20260407-001"
```

**第六步：覆盖 Step 配置（临时调试）**

```bash
# 用测试脚本替代正式脚本，不修改 Job 定义
curl -s -X POST "http://localhost:8080/jobs/$JOB_ID/trigger?wait=true" \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "override": {
      "backup": { "script": "/tmp/dry_run_backup.sh" }
    }
  }'
```

**第七步：查询执行详情（stdout / stderr）**

```bash
# 查看单次执行的每步结果
curl -s "http://localhost:8080/executions/$EXEC_ID" \
  -H "Authorization: Bearer xxx" | jq '{
    status,
    trigger_type,
    triggered_at,
    steps: [.steps[] | {step_id, status, exit_code, stdout, stderr}]
  }'
```

示例响应：

```json
{
  "status": "success",
  "trigger_type": "manual",
  "triggered_at": "2026-04-07T10:30:00Z",
  "steps": [
    {
      "step_id": "backup",
      "status": "success",
      "exit_code": 0,
      "stdout": "Backup completed: /data/backup-20260407.tar.gz\n",
      "stderr": ""
    },
    {
      "step_id": "notify",
      "status": "success",
      "exit_code": 0,
      "stdout": "",
      "stderr": ""
    }
  ]
}
```

**第八步：查询该 Job 的所有手动触发历史**

```bash
curl -s "http://localhost:8080/executions?job_id=$JOB_ID&limit=10" \
  -H "Authorization: Bearer xxx" | jq '[.[] | {id, status, trigger_type, triggered_at}]'
```

### GET /executions/{id}（查看单次执行详情）

```bash
curl http://localhost:8080/executions/<execution-id> \
  -H "Authorization: Bearer xxx"
```

响应包含完整执行信息及每个 Step 的 stdout/stderr：

```json
{
  "id": "exec-uuid",
  "job_id": "job-uuid",
  "trigger_type": "manual",
  "triggered_by": "api",
  "triggered_at": "2026-03-14T04:00:00Z",
  "scheduled_at": null,
  "status": "success",
  "steps": [
    {
      "step_id": "backup",
      "status": "success",
      "stdout": "...",
      "stderr": "",
      "started_at": "...",
      "finished_at": "..."
    }
  ]
}
```

### POST /send（即时执行）

无需创建 Job，直接提交 Steps 执行。AI Agent / CI 调用入口。

**顶层请求字段：**

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `steps` | array | ✅ | 要执行的 Step 列表，按 `order_index` 顺序依次执行 |
| `timezone` | string | ❌ | 时区，影响消息模板中时间变量（如 `{{now}}`）的渲染。默认使用系统时区。示例：`"Asia/Shanghai"`、`"Asia/Kuala_Lumpur"`、`"UTC"` |

**steps 子字段（每个 Step）：**

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `step_id` | string | ✅ | — | Step 唯一标识，后续 Step 通过 `(index .steps "step_id")` 引用前置结果 |
| `order_index` | int | ❌ | 0 | 执行顺序（从小到大），相同值按提交顺序执行 |
| `type` | string | ✅ | — | Step 类型：`shell` / `webhook` / `notification` |
| `config` | object | ✅ | — | Step 具体配置，内容因 `type` 而不同（见下方各类型说明） |
| `timeout` | int | ❌ | 300 | 超时秒数，超时后强制终止该 Step |
| `retry` | int | ❌ | 1 | 最大执行次数（1 = 不重试），失败后按 2s → 5s → 10s 退避重试 |
| `continue_on_error` | bool | ❌ | true | 该 Step 失败后是否继续执行后续 Step |

```bash
curl -X POST http://localhost:8080/send \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{
    "timezone": "Asia/Kuala_Lumpur",
    "steps": [
      {
        "step_id": "alert",
        "order_index": 1,
        "type": "notification",
        "config": {
          "channels": ["tg_ops"],
          "message_template": "部署完成 🚀"
        }
      }
    ]
  }'
```

响应：

```json
{
  "execution_id": "uuid",
  "status": "success",
  "steps": [
    { "step_id": "alert", "type": "notification", "status": "success", "..." : "..." }
  ]
}
```

### Stats

```bash
curl http://localhost:8080/stats -H "Authorization: Bearer xxx"
```

### SMTP Diagnostics

当邮件不通时，可直接调用 SMTP 诊断接口，查看 DNS 解析、TCP、greeting、EHLO、STARTTLS、AUTH、`MAIL FROM`、`RCPT TO` 各阶段。

```bash
# 使用全局 fallback SMTP 配置诊断
curl -X POST http://localhost:8080/diagnostics/smtp \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{}'

# 按 provider 诊断，并指定收件人
curl -X POST http://localhost:8080/diagnostics/smtp \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"provider_id":"smtp_ops","to":"ops@company.com"}'

# 按 channel 诊断，自动复用 channel/provider 绑定关系
curl -X POST http://localhost:8080/diagnostics/smtp \
  -H "Authorization: Bearer xxx" \
  -H "Content-Type: application/json" \
  -d '{"channel_id":"mail_ops"}'
```

示例响应（截断）：

```json
{
  "source": "fallback",
  "diagnostic": {
    "host": "smtp.gmail.com",
    "resolved_addresses": ["198.18.0.23"],
    "suspected_fake_ip": true,
    "failed_stage": "smtp_greeting",
    "error": "EOF (...)",
    "hint": "resolved to 198.18.0.23 in 198.18.0.0/15 ..."
  }
}
```

如果你看到 `198.18.0.0/15` 之类地址，通常不是 SMTP 服务真实公网 IP，而是代理/VPN 工具的 Fake-IP 模式在拦截 DNS；这种情况下，应用代码即使没有主动走代理，邮件仍可能因为宿主机网络环境而失败。

---

## 配置

`config.yaml`：

```yaml
server_port: "8080"
db_path: "./reminder.db"
api_token: "your-secret-token"   # 必须设置

telegram:
  bot_token: "<bot-token>"       # 全局默认（channel 无 provider 时用）

smtp:
  host: "smtp.gmail.com"
  port: 587
  user: "you@gmail.com"
  pass: "app-password"
  from: "you@gmail.com"

scheduler:
  workers: 10
  queue_size: 100
  max_lateness: 1m    # 超过此时间的历史任务直接丢弃，不补跑

queue:
  type: "memory"
  workers: 10
  size: 1000
  rate_limit_per_sec: 20

webhook:
  enabled: true
  base_url: "https://your-host.com"
  timeout_seconds: 5
```

环境变量覆盖（优先级高于 yaml）：`API_TOKEN`、`DB_PATH`、`SERVER_PORT`、`TELEGRAM_BOT_TOKEN`、`SMTP_HOST`、`SMTP_PORT`、`SMTP_USER`、`SMTP_PASS`、`SMTP_FROM`

### 邮件排障提示

- `smtp greeting ... EOF`：通常表示 TCP 建连后、SMTP banner 前就被断开，更像网络路径、Fake-IP、透明代理、出站端口策略问题，而不是密码错误。
- `smtp AUTH ...`：通常表示账号、应用专用密码或认证方式不匹配。
- `smtp MAIL FROM ...` / `smtp RCPT TO ...`：通常是发件人、收件人或服务商策略限制。
- 如果系统启用了 Shadowrocket、VPN、透明代理或 Fake-IP DNS，请优先检查：
  - `smtp.gmail.com` 是否被解析到 `198.18.0.0/15`
  - 587/465 出站端口是否被分流或拦截
  - 是否需要把 SMTP 域名加入直连规则，而不是走代理/Fake-IP

> **Scheduler 调度策略（No-Catchup 模式）**
>
> Kind Reminder 使用标准 cron 语义：**服务停机期间的任务不会在恢复后补跑**。
>
> - 每 30s tick 一次，触发 `next_run_at ≤ now` 的 Job
> - tick 到达时，如果 `now - scheduled_at > max_lateness`（默认 1 分钟），该次执行被丢弃，`next_run_at` 直接推进到下一个未来时间点
> - 服务重启后同样适用：历史 `next_run_at` 自动快进，不触发补偿执行

---

## Docker 部署

Compose 从本仓库的 Dockerfile 构建。对新部署，可以直接以宿主数据目录的 UID/GID 启动服务。

```bash
mkdir -p data scripts
chmod 700 data
cp config.yaml.example config.yaml
chmod 600 config.yaml
REMINDER_USER="$(id -u):$(id -g)" docker compose up -d --build
```

旧部署默认沿用容器 UID 0，以兼容已有 SQLite、WAL 和脚本的所有权。切换 UID 前，确认服务账户可读配置、可写整个 data 目录，并按任务需要授权 scripts。仅需读取脚本时可将该 mount 设为 `:ro`。应用仅监听 8080，无需 Linux capabilities；只运行普通任务的部署可在 Compose override 中设置 `cap_drop: [ALL]`。默认开启 no-new-privileges 和 256 个 PID 的上限，CPU 和内存限额按任务负载配置。Base image 固定 multi-arch digest，apk 安装仍依赖 Alpine 仓库。

### Security boundaries

同一个 Bearer Token 赋予完整 operator 权限，包括创建任务、覆盖 script、手动 trigger 和读取执行结果。/health 和静态 /ui 公开，Dashboard 读取数据时仍需 Token。仅在受信任的 origin 通过 TLS 使用 Dashboard；浏览器会在该 origin 的 localStorage 保存 Token。

每个实例最多同时处理 64 个已认证请求；手动 execution 与 cron worker 分开计数，手动并发上限取 WORKERS。满载返回 429。普通请求 body 上限为 1 MiB，trigger 为 64 KiB，超限返回 413。保留长任务同步响应，Header / Read / Idle timeout 分别为 10 / 30 / 60 秒。

Shell 以服务用户运行，script 是 operator 明确提交的程序，服务不会将任务标题、模板或其他 step 的输出插入 shell script。Timeout 会终止同一 process group 的子进程；主动脱离该 group 的程序需要宿主级隔离。stdout / stderr 各保留 64 KiB，结果写入 SQLite。请避免将 Credential 输出到结果里。默认继承 PATH、HOME、USER、LOGNAME、SHELL、LANG、LC_ALL、LC_CTYPE、TZ 和临时目录变量；需要自定义环境变量的任务可在服务环境中设置逗号分隔的 SHELL_ENV_ALLOWLIST。此限制降低意外继承，Shell 仍具有服务账户的文件和网络权限。

Webhook 接受 operator 指定的 HTTP(S) 地址，包括 localhost 和内网服务。Redirect 仅允许同 scheme、同 host 和端口；跨 origin 的 endpoint 请填写最终 URL。执行器读取最多 8 KiB 响应。DNS 解析和 Cloud Metadata 访问受服务账户所在网络控制；同一 operator 也能经 Shell 访问网络。需要限制目标时应在容器或宿主 egress 层控制实际目的地址，并覆盖代理和 IPv6 路径。SMTP 有 Credential 时要求经过证书验证的 STARTTLS 和 AUTH，无 Credential 的内部 relay 可继续使用。

macOS PLIST 是用户显式安装到 ~/Library/LaunchAgents 的服务定义，RunAtLoad / KeepAlive 管理单实例，alice exec 注入 Credential。restart.sh 使用当前 GUI 用户的 launchctl，无需 sudo。backup_state.sh 先复制 SQLite、配置、脚本和 PLIST 到私有临时目录，再加密上传；原始文件、解密后的 Restore 目录和 SQLite 中的 provider config 都可能含明文。restore.sh 需要 Python 3，仅展开到新建的私有目录供人工检查，普通文件权限为 0600，可执行脚本为 0700。人工恢复前停服、保留原状态并检查目标路径、文件所有者及 SQLite WAL；复核脚本与 PLIST 后再启动服务。完成后移除解密目录。

---

## Step 控制字段

| 字段 | 默认值 | 说明 |
|------|-------|------|
| `timeout` | 300s | 超时秒数，超时后强制终止 |
| `retry` | 1 | 最大执行次数（1=不重试）|
| `continue_on_error` | true | 失败后是否继续执行后续 step |

Retry backoff：2s → 5s → 10s（固定）

**执行级状态语义**：当 `continue_on_error=true` 且某 step 失败时，该 step 的 `status=failed` 会记录到 `execution_step`，但 `execution.status` 仍然保持 `success`（除非后续某个 `continue_on_error=false` 的 step 失败）。换句话说：step 级失败不会自动冒泡到 execution 级失败。如果你的 notification step 需要根据 execution 整体结果判断成功/失败，应直接读取前置 step 的 `(index .steps "...").Status` 字段。

---

## 系统边界（v2 不支持）

- 分布式调度 / 多节点
- DAG（仅支持线性 steps）
- Shell 沙箱安全隔离
- Webhook / Notification retry（executor 级别）
- MQ 队列后端

## License

MIT — see [LICENSE](LICENSE).
