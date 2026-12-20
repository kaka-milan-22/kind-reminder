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
| `script` | string | ✅ | 通过 `/bin/sh -c` 执行的命令或脚本路径，支持管道和重定向 |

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
> - `stdout` / `stderr` 同样可在模板中引用，各捕获最多 64 KiB，写入 SQLite 和返回的记录各保留前 8 KiB

---

### webhook

向外部 HTTP 服务发起请求，`body` 和 `headers` 均支持模板渲染。

**config 字段：**

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|------|------|------|--------|------|
| `url` | string | ✅ | — | 目标请求地址 |
| `method` | string | ❌ | `POST` | HTTP 方法，支持 `GET` `POST` `PUT` `PATCH` `DELETE` `HEAD` `OPTIONS` |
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
> - 响应体（最多 8 KiB）会记录到该 Step 的 `stdout`，可供后续 Step 引用

---

### notification

通过已配置的 Channel 发送消息，消息标题和正文均支持模板渲染。

**config 字段：**

| 字段 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `channels` | array | ✅ | Channel ID 列表（在 `/channels` 接口中创建），逐一发送，retry 时只重试尚未成功的 Channel |
| `message_template` | string | ❌ | 消息正文，支持模板渲染，可引用前置 Step 结果和 `.now` 时间 |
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
| `.Stdout` | Shell 标准输出最多 64 KiB，Webhook 响应体最多 8 KiB |
| `.Stderr` | Shell 标准错误最多 64 KiB |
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

### Dashboard

在受信任的 origin 打开 `/ui`，使用 Bearer Token 读取数据。选择 **New job** 或 **Edit** 后，**Validate** 会把当前完整草稿提交到 `POST /jobs/dry-run`。即使 HTTP 返回 200，也要看 **Draft valid** 或 **Draft invalid**。点击错误可以定位到对应字段，**Runtime only** 列出只能在执行时确认的事项。修改草稿后需要重新 Validate。验证不会保存、触发 Job 或发送通知。

Watchdog 和 Failure Policy 默认关闭。勾选后可以分别选择 Channel。Failure Policy 的 cooldown 留空使用 1h。**Save changes** 只 PATCH 相对打开时发生变化的字段，修改 steps 或某项策略时会整体替换对应字段，取消勾选已启用的策略会提交 `null`。如果编辑期间 Failure Policy 停用了 Job，只改标题不会重新启用调度。保存失败时保留输入。

Jobs 表按浏览器本地时间显示最近成功时间，并列出 Failure Policy 的连续失败计数。**Refresh** 可更新监控状态。Recent executions 的 Job 筛选按 `job_id` 精确匹配，可与 status 和 include ad-hoc 一起使用。更改筛选会回到第一页。查看 `/send` 的记录时选择 **All jobs** 并勾选 **include ad-hoc**。

### POST /jobs/dry-run

需要与 `POST /jobs` 相同的 Bearer 认证和 Job JSON。建议先用 Dry Run 检查配置，再决定是否创建。下面的请求体也演示了两个可选监控设置，假设系统已有 `ops` Channel。

```json
{
  "title": "Daily check",
  "cron": "0 8 * * *",
  "timezone": "Asia/Shanghai",
  "enabled": true,
  "steps": [
    {"step_id":"check","type":"shell","config":{"script":"printf healthy"}},
    {"step_id":"report","type":"notification","config":{
      "channels":["ops"],"message_template":"{{ .steps.check.Stdout }}"
    }}
  ],
  "watchdog": {"max_success_interval":"26h","channels":["ops"]},
  "failure_policy": {
    "consecutive_failures":3,
    "alert_channels":["ops"],
    "cooldown":"6h",
    "notify_on_recovery":true,
    "auto_disable":false
  }
}
```

未认证返回 HTTP 401，非法 JSON 或未知请求字段返回 400。可解析的请求返回 200，检查 `valid`、`issues` 和 `runtime_only`。例如缺少通知 Channel 时，`valid` 为 false，`issues` 指出 `steps[1].config.channels[0]`。响应不会回显脚本、URL、模板或 Provider 配置。

Dry Run 只读本地数据，检查 cron、timezone、step 配置、Go template 语法、静态前置引用和 Channel 与 Provider 的绑定。括号链、`with`、`range` 和可确定类型的变量访问也会检查。例如 `{{with .steps}}{{.check.Status}}{{end}}` 要求 `check` 排在当前 step 之前。未绑定 Provider 时会检查已配置的 fallback。Webhook Channel 也可直接使用绝对 HTTP(S) URL。Dry Run 不存 Job 或 execution，不入队，不运行命令、不发送通知，也不访问外部服务。动态索引、运行输出、凭据有效性和网络可达性只能在实际运行时确认。

### Job Watchdog 与 Failure Policy

`POST /jobs` 和 `PATCH /jobs/{id}` 接受上例的两个独立设置。默认均关闭。PATCH 省略某项保留其设置，提供对象时整体替换，传 `null` 关闭该项。Channel 列表必须非空且无重复。间隔和 cooldown 使用正的 Go duration，例如 `30m`、`24h`。GET Job 会返回已启用的设置。

**Watchdog** 在 Go 服务进程内独立于 scheduler 运行，启动时检查一次，此后每 300 秒（5 分钟）检查。即使显式配置了 Watchdog，cron 触发间隔小于或等于 5 分钟的 Job 也会跳过。这个筛选只影响 Watchdog，Job 执行、Failure Policy 和 cooldown 均保持原规则。

每次扫描检查 cron 覆盖的完整日内时段。跨午夜时，只有相邻两天都允许执行才计算该间隔。若下一次触发前后 24 小时内发生时区切换，还会按实际经过时间检查切换前后的相邻触发。例如 `*/5 9-17 * * MON-FRI` 会跳过，`*/6 * * * *` 和 `0 * * * *` 仍检查。不均匀的 cron 会计入跨小时的间隔，例如 `*/7 * * * *` 从第 56 分钟到下一小时整点仅隔 4 分钟，也会跳过。执行耗时和 `max_success_interval` 不参与频率判断。

符合频率条件的 Job 即使停用调度也受监控，以发现意外禁用。以最近一次 cron 或 manual 成功结束时间为基准，从未成功的 Job 从启用监控时开始计时。达到 `max_success_interval` 后在下一次检查时发一次告警，直到再次成功才重新计时。整个进程或主机离线期间无法发出进程内告警，重启后才会检查。

**Failure Policy** 只统计启用该策略后的 cron 和 manual 终态，每个 failed execution 计一次。step retry、跳过的调度、`/send` 和告警本身不计数。退出中断和启动恢复标记的 failed 也计入。每轮故障首次达到 `consecutive_failures`（至少 1）时，系统为每个策略 Channel 生成失败告警。若该 Channel 的 Watchdog 告警尚未领取，失败告警会替代它。已领取的 Watchdog 不影响首次失败告警。持续失败时，距该 Channel 上一次失败告警满 `cooldown` 后的下一次失败才再次通知，默认 1 小时。

成功后清零并结束本轮故障。若已达到失败阈值且 `notify_on_recovery=true`，首次成功为每个策略 Channel 生成一次恢复通知。该选项和 `auto_disable` 默认均为 false。显式启用 `auto_disable` 后，达到阈值会禁用后续 cron 调度。manual 仍可执行，恢复成功后需显式 PATCH `enabled` 为 true 才重启调度。

监控状态与尚未领取的告警保存在 SQLite，独立于 history retention。发送前按 Channel 领取告警，网络 I/O 在 transaction 之外进行。已领取告警按 at-most-once 尝试投递，失败会记录日志。进程在领取后崩溃、网络异常或 shutdown 取消投递时可能丢失本次通知。未领取的告警会在下次启动继续处理，关闭策略或移除接收 Channel 会取消对应待发告警。

受认证的 `GET /jobs`、`GET /jobs/{id}` 和 PATCH 成功响应中包含只读的 `monitoring` 对象。创建和更新时请省略这个对象。

| 字段 | 含义 |
|------|------|
| `consecutive_failures` | 当前 Failure Policy 计数，成功或关闭策略后归零 |
| `last_success_at` | 最近一次 cron 或 manual 成功结束的时间，无记录时为 `null` |
| `disabled_reason` | 仅停用时返回。可取 `failure_policy`、`manual`、`created_disabled`（创建时已关闭）或 `unknown`（旧数据缺少来源） |

停用来源保留到重新启用调度。手动执行成功、删除策略、重启和清理 history 都不会改变来源。

### Executions

```bash
# 列出执行历史（含每步详情）
curl "http://localhost:8080/executions?limit=50&offset=0&job_id=<id>" \
  -H "Authorization: Bearer xxx"

# 包含 /send 的即时执行
curl "http://localhost:8080/executions?include_adhoc=true" \
  -H "Authorization: Bearer xxx"
```

支持 `limit`（默认 50，最大 500）、`offset`、`job_id`、`status`（running、success 或 failed）和 `include_adhoc`。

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
| `timezone` | string | ❌ | 时区，影响消息模板中时间变量（如 `{{.now}}`）的渲染。默认使用 UTC。示例：`"Asia/Shanghai"`、`"Asia/Kuala_Lumpur"`、`"UTC"` |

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

Shell 以服务用户运行，script 是 operator 明确提交的程序，服务不会将任务标题、模板或其他 step 的输出插入 shell script。Timeout 会终止同一 process group 的子进程；主动脱离该 group 的程序需要宿主级隔离。stdout / stderr 各捕获最多 64 KiB，写入 SQLite 和响应的内容各限制为 8 KiB。请避免将 Credential 输出到结果里。默认继承 PATH、HOME、USER、LOGNAME、SHELL、LANG、LC_ALL、LC_CTYPE、TZ 和临时目录变量；需要自定义环境变量的任务可在服务环境中设置逗号分隔的 SHELL_ENV_ALLOWLIST。此限制降低意外继承，Shell 仍具有服务账户的文件和网络权限。

Webhook 接受 operator 指定的 HTTP(S) 地址，包括 localhost 和内网服务。Redirect 仅允许同 scheme、同 host 和端口；跨 origin 的 endpoint 请填写最终 URL。执行器读取最多 8 KiB 响应。DNS 解析和 Cloud Metadata 访问受服务账户所在网络控制；同一 operator 也能经 Shell 访问网络。需要限制目标时应在容器或宿主 egress 层控制实际目的地址，并覆盖代理和 IPv6 路径。SMTP 有 Credential 时要求经过证书验证的 STARTTLS 和 AUTH，无 Credential 的内部 relay 可继续使用。

macOS PLIST 是用户显式安装到 ~/Library/LaunchAgents 的服务定义，RunAtLoad / KeepAlive 管理单实例，alice exec 注入 Credential。restart.sh 使用当前 GUI 用户的 launchctl，无需 sudo。backup_state.sh 先复制 SQLite、配置、脚本和 PLIST 到私有临时目录，再加密上传；原始文件、解密后的 Restore 目录和 SQLite 中的 provider config 都可能含明文。restore.sh 需要 Python 3，仅展开到新建的私有目录供人工检查，普通文件权限为 0600，可执行脚本为 0700。人工恢复前停服、保留原状态并检查目标路径、文件所有者及 SQLite WAL；复核脚本与 PLIST 后再启动服务。完成后移除解密目录。

---

## Step 控制字段

| 字段 | 默认值 | 说明 |
|------|-------|------|
| `timeout` | 300s | 超时秒数，超时后强制终止 |
| `retry` | 1 | 最大执行次数（1=不重试）|
| `continue_on_error` | true | 失败后是否继续执行后续 step |

cron、manual 和 `POST /send` 共用 PipelineRunner。`steps` 必须非空，按 `order_index` 升序执行，省略按 0 处理，同值保持提交顺序。`step_id` 需唯一，长度 1 到 128 个字符，以字母、数字或下划线开头，其余字符还允许点、冒号和连字符。创建、PATCH 合并后的 Job、即时请求和 manual override 均在执行前检查配置和模板语法。PATCH 中提交 `steps` 会整体替换，省略则保留原 ID。

`timeout` 每次尝试最多 86400 秒，`retry` 最多 10 次，两个字段省略或填 0 均取默认值，负数会返回 HTTP 400。retry 总次数包含第一次，退避依次为 2 秒、5 秒、10 秒，此后固定 10 秒，取消可中断等待。每个 step 保存一条最终结果，耗时包含重试等待。任一 step 最终失败，execution 即为 failed。`continue_on_error` 只控制是否继续后续 step。模板可读取 `{{ (index .steps "backup").Status }}`。

## Execution history

默认保留所有历史。按需在 YAML 设置 `history.retention`（`history` 下的 `retention: 720h`），或设置环境变量 `HISTORY_RETENTION=720h`。使用 Go duration 格式，0 关闭。启用后启动时和每小时最多清理 100 条已过期的 success 或 failed execution 及其 step。保留 running、pending、没有结束时间及携带 Idempotency-Key 的记录。cron 时间去重键单独保留，避免清理后重复执行。历史列表默认每页 50 条，最多 500 条。

---

## 系统边界（v2 不支持）

- 分布式调度 / 多节点
- DAG（仅支持线性 steps）
- Shell 沙箱安全隔离
- Webhook / Notification retry（executor 级别）
- MQ 队列后端

## License

MIT — see [LICENSE](LICENSE).
