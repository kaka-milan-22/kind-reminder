# Kind Reminder v2

**API-first 自动化调度与执行引擎（单机版）**

Kind Reminder 是一个轻量级任务编排系统：

* Go + SQLite（WAL）
* Cron 调度
* Job = 有序 Steps
* 支持 Shell / Webhook / Notification
* Step 输出可被后续 Step 引用
* 原子并发控制
* Docker 单机部署

---

# 一、核心模型

## 资源关系

```
provider   = 发送能力（SMTP / Telegram / Webhook endpoint）
channel    = 收件目标 + provider
job        = 调度规则 + steps
step       = 单个执行单元
execution  = 一次 job 触发
step_run   = 单个 step 执行结果
```

---

## 执行路径

```
scheduler tick
  → due job
    → INSERT execution(status=running)
      (唯一约束保证同 job 不并发)
        → load steps ordered
          → for step:
              executor.Execute(ctx, step)
              save step_run
              ctx.results[step_id] = result
              if failed AND !continue_on_error:
                   stop
        → update execution final status
```

---

## 数据流

```
job → steps → executor → RunContext → template → notifier/http/shell
                              ↑
                        step results map
```

---

# 二、数据库设计

## jobs

```
id TEXT PK
cron_expr TEXT NOT NULL
timezone TEXT NOT NULL
title TEXT
enabled INTEGER NOT NULL DEFAULT 1
next_run_at TIMESTAMP
last_run_at TIMESTAMP
created_at TIMESTAMP
updated_at TIMESTAMP
watchdog TEXT
failure_policy TEXT
last_success_at TIMESTAMP
monitor_state TEXT NOT NULL DEFAULT '{}'
disabled_reason TEXT
```

---

## job_steps

```
id TEXT PK
job_id TEXT NOT NULL
step_id TEXT NOT NULL
order_index INTEGER NOT NULL
position INTEGER NOT NULL
type TEXT NOT NULL
config_json TEXT NOT NULL
timeout INTEGER
retry INTEGER DEFAULT 0
continue_on_error INTEGER DEFAULT 1
```

### 必须约束

```
UNIQUE(job_id, step_id)
FOREIGN KEY(job_id) REFERENCES jobs(id) ON DELETE CASCADE
```

保证：

* step 可稳定引用
* 执行顺序由 order_index 和提交时的 position 共同决定

---

## executions

```
id TEXT PK
job_id TEXT NOT NULL
scheduled_at TIMESTAMP
legacy_scheduled_at TIMESTAMP
started_at TIMESTAMP
finished_at TIMESTAMP
status TEXT NOT NULL
error TEXT
```

### 并发控制核心

```sql
CREATE UNIQUE INDEX uniq_running_job
ON executions(job_id)
WHERE status='running' AND job_id != '__adhoc__';

CREATE UNIQUE INDEX idx_exec_job_sched
ON executions(job_id, scheduled_at)
WHERE scheduled_at IS NOT NULL;
```

插入 running execution 时：

* 成功 → 获得执行权
* 同一 job 正在运行，或同一 cron 时间已有 execution → scheduler skip

无需 SELECT，无 TOCTOU。adhoc execution 允许同时运行多个。

---

## execution_steps

```
id TEXT PK
execution_id TEXT NOT NULL
step_id TEXT NOT NULL
type TEXT NOT NULL
status TEXT NOT NULL
started_at TIMESTAMP
finished_at TIMESTAMP
exit_code INTEGER
stdout TEXT
stderr TEXT
error TEXT
```

Shell 各捕获最多 64 KiB 的 stdout 和 stderr，SQLite 与 API 返回的 step 记录各保留前 8 KiB。

---

## schema_migrations

```
version INTEGER PRIMARY KEY
applied_at TIMESTAMP
```

启动时自动执行未应用 migration。每个版本的 schema 变更和版本记录在同一个 SQLite transaction 中提交。

v4 升级时，migration 5 在替换 `executions` 前暂存 `execution_steps`，替换后按原顺序恢复，始终保持 foreign keys 开启。v6 为已有 v5 数据库恢复 cron 时间的唯一约束。历史重复记录中，最小 rowid 保留 `scheduled_at`，其余记录的时间移至 `legacy_scheduled_at` 并记录重复数量。API 仍返回原定时间、execution ID 和 step 明细。旧版升级已经丢失的历史无法从现有数据重建。

---

# 三、Go 抽象

## Step

```go
type Step struct {
    StepID string
    Type   string
    Config json.RawMessage

    Timeout int
    Retry   int
    ContinueOnError bool
}
```

---

## StepResult

```go
type StepResult struct {
    Status   string // success / failed
    ExitCode int
    Stdout   string
    Stderr   string
    Error    string
}
```

不要用 Error 字符串推断状态。

---

## RunContext

```go
type RunContext struct {
    ExecutionID string
    JobID string
    Job *Job

    Results map[string]StepResult
}
```

这是 steps 数据桥。

---

## PipelineRunner 与配置检查

cron、manual 和 adhoc 先经各自入口取得执行权，再统一调用 `internal/pipeline.PipelineRunner`。runner 按稳定顺序串行执行并统一写入 step、execution 终态。请求取消和各 attempt 的 timeout 独立。manual 采用通过校验的配置快照，override 只合并 config 字段，保留原 Job。HTTP 断开时不取消已接收的 manual。

`POST /jobs/dry-run` 使用与创建 Job 相同的 validator，另做只读 Channel 和 Provider 检查。模板检查遍历 Go template AST，沿括号链、变量、`with`、`range` 和命名模板传递可确定的类型，检查静态引用的执行先后关系和结果字段，不执行模板。动态值留到运行时处理。

## Executor 接口

```go
type Executor interface {
    Execute(ctx context.Context, runCtx *RunContext, step Step) StepResult
}
```

* `ctx`：生命周期/取消/timeout（技术控制）
* `runCtx`：业务数据桥（step 结果、job 信息）

Runner 调用：

```go
stepCtx, cancel := context.WithTimeout(parentCtx, step.Timeout)
defer cancel()
res := executor.Execute(stepCtx, runCtx, step)
```

---

# 四、Executor 设计

## ShellExecutor

config:

```json
{
  "script": "/app/scripts/backup.sh"
}
```

行为：

* 用 `/bin/sh -c` 解释 script，超时终止 process group
* capture stdout/stderr
* 超时 kill
* exit_code!=0 → failed
* retry 按 step.retry



---

## WebhookExecutor

config:

```json
{
  "method": "POST",
  "url": "https://example/api",
  "headers": {
    "X-Token": "{{.job.ID}}"
  },
  "body_template": "backup={{(index .steps \"backup\").ExitCode}}"
}
```

行为：

* 渲染模板（headers/body）
* 默认 timeout=10s
* 记录 status code + body（截断）
* HTTP >=400 → failed

---

## NotificationExecutor

config:

```json
{
  "channels": ["tg_ops"],
  "message_template": "backup ok {{(index .steps \"backup\").Stdout}}"
}
```

行为：

* 渲染模板
* 查 channel → provider
* 调 notifier 发送
* Runner 对失败的 step 执行 retry。NotificationExecutor 按 execution 和 step 记录成功的 channel ID，后续 attempt 只发送尚未成功的 channel。最终结果合并所有 attempt 的成功数和最后仍失败的 channel。
* SMTP 在 DATA 结束后收到最终 `250` 即算提交成功。之后的 QUIT 最多等待 1 秒，受原有 deadline 限制。此时即使连接断开或未收到 `221`，也不会重发已确认的邮件。

---

# 五、模板系统

使用：

```
text/template
```

上下文：

```go
{
  "job":   ctx.Job,
  "steps": ctx.Results,
  "now":   time.Now(),
}
```

规则：

* 模板错误 → step.status=failed
* 写入 execution_steps.error

所有 executor 行为一致。

---

# 六、Runner 逻辑

伪代码：

```
// execution 已成功创建
FOR step ordered:

    attempts = max(1, step.retry)

    FOR i in 1..attempts:

        res = executor.Execute()

        IF res.status == success:
            break

        IF i < attempts:
            wait_until_backoff_or_cancel(i)  // 2s / 5s / 10s

    save execution_step
    ctx.results[step_id] = res

    IF res.status=failed:
        record failure
        IF !continue_on_error:
            break

mark execution failed if canceled or any step failed, otherwise success
```

Retry 规则：

* retry 在 Runner 层统一实现
* executor 只执行一次
* cron、manual 和 `/send` 均按 step 汇总 notification 结果
* backoff 固定：1st=2s，2nd=5s，3rd=10s

---

# 七、Scheduler

* tick = 30s
* 查询 next_run_at ≤ now（截断到分钟）
* 同一个 transaction 内尝试创建 running execution 并推进 schedule
* commit 后才写入 memory queue。入队失败时把 execution 标记为 failed

## No-Catchup 模式（标准 cron 语义）

每次 `dispatchJob` 只检查当前记录的时间，超出 `max_lateness` 就跳过。

```
lateness = now - scheduledAt
next = cron.Next(max(now, scheduledAt).In(jobTZ))
ClaimDueJob(job, executionID, next, lateness > max_lateness)
```

`NextRunAfter` 直接求严格晚于两个时间的第一次触发，无法计算时返回错误。过期、同一 job 正在执行或 cron 时间重复时只推进 `next_run_at`。成功 claim 才更新 `last_run_at`。若 job 已删除、禁用或 schedule 已变化，则回滚本次 claim。并发 PATCH 基于过期版本更新时返回 HTTP 409。

### 行为示例

```
cron: 0 */2 * * *

12:00 ✔ 执行
13:00 服务停止
14:00 错过 → 丢弃（不执行）
15:30 服务恢复
16:00 ✔ 正常执行
```

## 并发控制

* job 间并发允许
* 同 job 不并发（DB partial unique index 约束）

## Job 监控

v8 为 Job 增加默认空的 `watchdog`、`failure_policy` 以及内部 `last_success_at`、`monitor_state` 字段。migration 从仍存在的 cron/manual 历史回填最近成功时间，不将旧失败计入新策略。v7、v8 均沿用单版本 transaction，升级失败时 schema 和版本一起回滚。

v9 增加可空的 `jobs.disabled_reason`。新 Job 创建时已关闭则记录 `created_disabled`。更新时只在 enabled 从 1 变为 0 的同一条 SQL 中写入 `manual` 或 `failure_policy`，重新启用时清空。旧记录保留 NULL，停用时对外显示 `unknown`。来源独立于成功后会重置的 `monitor_state`，也独立于 history 和当前策略配置。

受认证的 Job 列表、详情和 PATCH 响应使用 `JobView`，查询 Job 时直接投影 `monitoring.consecutive_failures`、`last_success_at` 和停用来源。列表无需逐 Job 查询 execution。请求 DTO、scheduler 的 Job 快照和 template 上下文均不含这组只读字段。Dashboard 对完整草稿执行 Dry Run，丢弃旧草稿的异步响应。保存时按打开表单时的快照计算 PATCH，服务端仍基于当前 Job 和 `updated_at` 做并发检查。

execution 仅从 running 或 pending 转换到终态时更新计数。状态变更、可选禁用和逐 Channel 的 `job_alerts` 待发记录原子提交。`monitor_state.Notified` 抑制同轮同 Channel 的重复 Watchdog，`FailureNotified` 单独记录每个 Channel 的失败告警时间。首次失败告警替代同轮同 Channel 尚未领取的 Watchdog。读取旧版 v8 已激活的故障状态时，会沿用原 Channel 的 cooldown，排除可确定为待领取 Watchdog 的时间戳。成功会清零失败计数，重置 Watchdog，并按配置写入一次恢复通知。

Watchdog 在启动时检查一次，随后每 300 秒检查。扫描包含显式启用监控且调度已禁用的 Job。进入逐 Job transaction 前，按 Job 时区解析 cron，遍历完整的小时和分钟组合。若首尾触发点跨午夜相隔不超过 5 分钟，再按原有月份和日期规则判断是否存在连续的有效日。五字段 cron 不限制年份，2000 至 2027 年覆盖平年和闰年各 7 种元旦星期组合。对下一次触发前后 24 小时内的时区切换，另用 `Next` 核对实际相邻间隔。任一间隔 ≤ 5 分钟即跳过该 Job，包括只在特定时段高频运行的情况。transaction 内核对 cron 和时区仍与扫描结果一致，再按最近成功时间或首次启用时间判断是否超期。投递待发 Watchdog 告警前再次检查当前频率，避免重启或 cron 变更后发出不再适用的告警。此筛选不影响调度、Failure Policy 或 cooldown。进程离线时无法报警。

`internal/monitor` 在主进程内运行。独立的投递 goroutine 在启动、收到本地信号和每次周期检查时读取待发记录。按 ID 顺序领取，每个 Channel 的投递上限 10 秒。先提交领取，再通过现有 notifier 投递，不生成 execution，不递归报警。领取后中断可能丢失该次投递，避免自动重放。退出时取消检查和投递并等待结束，尚未领取的记录保留到重启。history retention 独立运行，启动和每小时各清理一批，默认不启用。

## 启动与 shutdown

启动时先绑定 HTTP listener，再对文件数据库旁的 `<db>.lock` 获取非阻塞独占 `flock`。端口或锁被占用时直接退出。获得锁后才运行 migration、将遗留的 running execution 标记为 failed，然后开始调度和接收请求。锁保持到 SQLite 关闭，覆盖 HTTP 释放端口后的 drain 阶段。锁文件保留在磁盘上，进程退出时系统释放锁。

收到退出信号后停止接收工作，允许已入队任务、manual 和 `/send` 最多继续运行 10 秒。到期取消 worker、retry 等待和请求，未启动的任务只记录失败。step 和 execution 收尾写入各有独立的 5 秒 timeout，等待收尾结束后再关闭 SQLite。中断的 execution 不自动重放。

客户端断开连接会取消 `/send`。manual trigger 已提交的 execution 继续执行，断开只结束客户端等待。

## 配置

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `scheduler.max_lateness` | `1m` | 超过此时间的历史任务丢弃，不补跑 |
| tick interval | `30s` | 调度轮询间隔（硬编码） |

---

# 八、API

## POST /jobs

创建 job

```
cron
timezone
title
enabled
steps[]
```

---

## GET /jobs

只返回 metadata（不含 steps）

---

## GET /jobs/:id

返回：

```
job + steps[]
```

---

## PATCH /jobs/:id

允许：

* cron/timezone/title/enabled
* steps（全量替换）

---

## DELETE /jobs/:id

删除 job（cascade steps）

---

## GET /executions

```
?limit=50&offset=0
```

返回：

```
execution + steps[]
```

默认 limit=50，最大=500。每页在同一个 read transaction 中先读 execution，再用一次 IN 查询读取全部 step，按 execution_id、rowid 分组。v7 重建 job_steps 保留原 ID，增加 position 和历史查询索引。EXPLAIN QUERY PLAN 测试覆盖时间排序、job/status 过滤、批量 step 查询与 retention 的部分索引。可选清理保留 keyed execution 和 retired_slots 中的 cron 去重键。

---

## POST /send

即时发送（无 job）

```
steps: [ notification | webhook | shell ]
```

内部：

* 创建临时 execution，`job_id="__adhoc__"`
* 执行 steps
* 返回结果

规则：

* `__adhoc__` 为系统保留 job_id
* scheduler 永远忽略该 job_id
* API 查询默认过滤：`WHERE job_id != '__adhoc__'`
* 如需查看：`GET /executions?include_adhoc=true`
* UNIQUE running index 排除 `__adhoc__`，允许同时运行多个

这是 AI / CI 调用入口。

---

# 九、Docker

```
/data/reminder.db
/data/executions/
/scripts/
```

compose:

```yaml
volumes:
  - ./data:/app/data
  - ./scripts:/app/scripts
```

---

# 十、最小实现顺序

1. DB schema + migration
2. execution unique index
3. runner 串行执行链
4. Shell executor
5. Notification executor
6. Webhook executor
7. template 层
8. API
9. scheduler

完成第 4 步即可端到端运行。

---

# 十一、系统边界（明确不做）

v2 不包含：

* 分布式调度
* MQ
* DAG（只支持线性 steps）
* shell 沙箱安全
* webhook retry
* provider metrics

这些留到 v3。

---

# 总结

Kind Reminder v2 的本质：

**单机确定性自动化执行引擎**

关键保证：

* DB 约束实现并发安全
* step 结果可引用
* executor 与 notifier 解耦
* migration 可持续升级

做到这些，它就不是提醒工具，而是可长期演化的自动化基础设施。
