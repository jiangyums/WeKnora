# upstream 异步任务与并发治理分析

> 分析对象：`upstream/main` @ `291ca9f57`（Tencent/WeKnora）
> 主题：异步任务与并发治理核心思想、两层解耦、6 池硬隔离、中间件栈、死信闭环、Redis 参数、分布式模型限流、Lite 模式对等实现与可观测性口径。

---

在 upstream/main（291ca9f57）中，WeKnora 的异步任务与并发治理核心思想是两层解耦：

- 第一层（Asynq Worker 池层）：只解决任务隔离与调度优先级（硬隔离避免互相饿死，队列权重决定出队偏好，但不做外部限流）。
- 第二层（Model Client 限流层）：只解决外部模型供应商的并发预算（以 model_id 为键做跨副本分布式信号量，且只限制后台任务，不阻塞用户交互对话）。

下面按源码实现逐层展开。

## 1. 6 池硬隔离拓扑与弹性借力

定义源头：`internal/types/task.go`（`queueDefinitions` 是单一事实来源，Worker 启动与运行时监控都读它，防止配置与监控漂移）。

### 1.1 每个池的配置与设计意图

| Pool | 默认并发 | 系统设置键 / 环境变量 | 订阅队列（权重） | 关键任务 |
|---|---:|---|---|---|
| core | 8 | `asynq.core_concurrency` / `WEKNORA_ASYNQ_CORE_CONCURRENCY` | chat_attachment (3)、default (1) | 聊天临时附件（更高权重，不被批量入库饿死）、文档解析、手工知识更新 |
| postprocess | 2 | `asynq.postprocess_concurrency` / `WEKNORA_ASYNQ_POSTPROCESS_CONCURRENCY` | postprocess (1) | `knowledge:post_process`（轻量扇出协调，不能被长文档解析堵在 default） |
| enrichment | 12 | `asynq.enrichment_concurrency` / `WEKNORA_ASYNQ_ENRICHMENT_CONCURRENCY` | summary (2)、multimodal (1)、graph (1)、question (1)、memory (1) | 摘要/表格摘要/自动打标/KB 画像、图片 OCR+Caption、图谱抽取、问题生成、长期记忆蒸馏 |
| maintenance | 4 | `asynq.maintenance_concurrency` / `WEKNORA_ASYNQ_MAINTENANCE_CONCURRENCY` | sync (2)、low (1) | 数据源同步、FAQ 导入、KB 克隆/删除、批量删/重解析/重嵌入/移动、索引删除 |
| shared | 6 | `asynq.shared_concurrency` / `WEKNORA_ASYNQ_SHARED_CONCURRENCY` | 复用 core + enrichment 共 7 个队列（SharedWeight） | 弹性借力层：Asynq Redis 出队是原子的，多 Server 订阅同队列仍保证每任务只执行一次 |
| wiki | 8 | `asynq.wiki_concurrency` / `WEKNORA_WIKI_ASYNQ_CONCURRENCY` | wiki (1) | wiki:ingest、wiki:finalize（模型重负载，独立隔离防止与主入库流水线互相拖垮） |

两个容易忽略的细节：

- `shared` 弹性池刻意排除 postprocess 与 maintenance（见 `QueueWeightsForSharedPool()`）：postprocess 需要低延迟保障；而 maintenance（批删、同步、克隆）耗时久，不能让它占满为在线入库准备的突发算力。
- 向后兼容队列名：`QueueMaintenance` 的物理 Redis 队列名刻意保留为 `"low"`，保证滚动发布期间旧版生产者入队的任务仍能被新 Worker 消费。

注意总默认并发：`UpstreamTotal() = 8+2+12+4+6 = 32`（不含独立的 wiki=8，加起来单实例共 40 个 worker goroutine）。

## 2. 中间件洋葱栈与死信闭环

源码：`internal/router/task.go`、`internal/middleware/asynqdl/asynqdl.go`、`internal/middleware/asynqdl/recover.go`。

6 个池共用一个 `asynq.ServeMux`，挂载顺序严格固定为 4 层：

```text
asynq.Server
  └─ 1. asynqdl.MiddlewareWithCallback(DeadLetterRepo, knowledgeFailer)   # 死信落库 + 终态回写
       └─ 2. asynqdl.RecoverMiddleware()                                  # panic → error
            └─ 3. backgroundTaskMiddleware()                              # 标记后台任务 + ModelActivity 归属
                 └─ 4. langfuse.AsynqMiddleware()                         # 恢复/创建 Trace & Span
                      └─ Business Handler
```

为什么顺序这么关键？

- RecoverMiddleware 必须紧跟死信中间件内层：Asynq 自带的 panic 恢复发生在最外层 processor（所有中间件之上）。如果没有 RecoverMiddleware，handler 发生 panic 会直接跳过 asynqdl 回调，导致最后一次重试失败的文档永远卡在 processing，只能等 housekeeping 定时扫尾。
- 仅在最后一次尝试写死信（isFinalAttempt）：判断 `asynq.GetRetryCount(ctx) >= asynq.GetMaxRetry(ctx)`（Asynq 在重试后自增 retry count）。前几次瞬时抖动只正常退避重试，避免产生噪音死信行。
- 死信回调跑在 `context.Background()` 上：`task_dead_letters` 插入与 `knowledgeFailer` 回调都刻意脱离任务 ctx（防止进程关闭取消任务 ctx 时把终态回写也一起取消），且用 `safeInvokeCallback` 包裹 recover，绝对不吞掉或篡改原任务 error。
- `taskTypesAffectingKnowledgeStatus` 刻意很窄：只有 `document:process`、`knowledge:post_process`、`manual:process` 进入死信时会把父 Knowledge.parse_status 置为 failed：不含 `image:multimodal`：单张图失败由 `isFinalAsynqAttempt` 计数收敛，其他图片可能仍成功；不含摘要 / 问题生成：它们有独立状态字段，不影响主入库终态。
- 后台归属标记 `taskActivity`：`backgroundTaskMiddleware` 注入 `types.WithBackgroundTask(ctx)` 与 `ModelActivity`；对于可能聚合多篇文档的 `wiki:ingest` / `wiki:finalize`，显式只记 `Source: "wiki"` + KBID + TaskID，避免把整批成本错误记在第一篇文档的发起人头上。

## 3. 重试退避、Redis 参数与优雅退出

源码：`internal/router/task.go`、`cmd/server/main.go`。

- Redis 操作超时：`WEKNORA_REDIS_OP_TIMEOUT_MS` 默认 500ms，且 `WriteTimeout = 2 × ReadTimeout`（吸收 BRPOPLPUSH 和高并发 DECR 引发的队头拥塞）。
- 定制重试退避（`asynqRetryDelayFunc`）：默认走 Asynq 指数退避（约 10s / 40s / 90s / 2.5m…）；唯独对 `service.ErrWikiIngestConcurrent` 改为固定 15s 退避。因为孤儿锁 TTL 通常 ≤60s，如果用指数退避，重启后可能白等 7–10 分钟锁过期 + 退避赶上。
- 非阻塞启动 + 双阶段退出：每个池调用 `srv.Start(mux)` 而非 `srv.Run(mux)`，避免 Asynq 抢占 OS 信号监听，与 `cmd/server/main.go` 的 SIGTERM 处理产生竞态。收到首个信号时，并行触发 `asynqCtrl.Stop()`（立刻停止向 Redis 拉取新任务）和 HTTP server.Shutdown；随后 ResourceCleaner 调用 `shutdownAsynqServers`，并发对 6 个池执行 Shutdown()（每个池 asynqShutdownTimeout = 5s 预算重叠，而不是串行叠加成 30s），未完成任务安全归还 Redis 供其他副本接管。

## 4. 分布式模型并发治理（internal/models/limiter）

源码：`internal/models/limiter/governor.go`、`internal/models/limiter/limiter.go`、`internal/models/chat/concurrency_wrapper.go`、`internal/models/embedding/concurrency_wrapper.go`。

### 4.1 为什么用 ZSET 而不是简单计数器？

多副本部署下，进程 crash 会导致普通 INCR/DECR 计数器永久泄漏。WeKnora 用 Redis ZSET 做自愈分布式信号量：

- Key：`weknora:modelsem:<modelID>`
- Member：每个占用槽位的唯一 UUID token
- Score：该租约的过期时间（unix ms），默认租约 `defaultLeaseTTL = 30s`

Lua 原子获取脚本（acquireScript）：

```text
ZREMRANGEBYSCORE key -inf now        -- 先清除所有已过期（例如进程崩溃遗留）的租约
ZCARD key < limit                    -- 检查当前存活持有数
未满则 ZADD key (now + ttl) token + PEXPIRE key (ttl * 2) 返回 1
否则返回 0（调用方用可复用 time.Timer 每 200ms 轮询）
```

### 4.2 续租的两个防坑细节（hold）

持有槽位期间每 `ttl/3`（10s）发送心跳，用 detached `context.Background()` 续租：

- 必须用 `ZAddXX`（仅更新已存在 member）：防止释放或过期刚好与心跳并发时，把已移除的 token 重新“复活”出来。
- 必须同时 `PExpire(key, ttl*2)`：获取脚本只在有人准入时刷新整个 key TTL；如果信号量长期打满且没有槽位周转，不续 key TTL 会导致整把锁在 2×TTL 后整 key 消失、瞬间放行超额并发。

释放函数由 `sync.Once` 保护（幂等）：关闭心跳协程 + `ZRem` 删除 token。

### 4.3 三个核心策略

- 只管后台、放过交互：`limiter.GateNamedN` 入口检查 `!types.IsBackgroundTask(ctx)` 直接返回 noop——批量入库风暴永远不会把用户的在线对话卡在信号量后面。
- 全面 Fail-Open：Redis 报错、nil limiter、或 ctx 取消时一律返回 noop（放行），把取消错误留给内层 HTTP 调用自行处理，保证治理组件故障永不拖垮模型流量。
- 支持免重启热更新：`limiter.SetGlobalLimit(limit)` 只改全局默认并发上限，不替换底层 limiter 实例，配合 `system_settings` 的 Redis Pub/Sub 动态调参。单模型可配置自身 `MaxConcurrency` 覆盖全局默认。

### 4.4 客户端包装层细节

- chat 包装器（`concurrencyChat`）处于最外层装饰器位置，使等待信号量的时间不计入内层 debug / Langfuse 耗时：
  - `AcquireForCall` 允许上层计费/计量调用在启动 attempt 计时之前先拿槽位，并返回一个 `acquired=true` 的浅拷贝防止重复获取。
  - `ChatStream` 会一直持有槽位直到流彻底 drain 完；如果下游消费者提前放弃读取或 `ctx.Done()` 触发，会起后台 `drain()` 排空上游 channel，防止阻塞上游生产者导致 goroutine 与槽位永久泄漏。
- embedding 包装器：同样通过 `limiter.GateNamedN` 受同一单例治理（按 embedding 自己的 modelID 分桶）。

## 5. Lite 无 Redis 模式对等实现

源码：`internal/router/sync_task.go`、`internal/models/limiter/limiter.go`。

无 Redis 时系统自动切换为进程内对等实现，上层业务无需分支：

- 任务执行：`SyncTaskExecutor` 替代 `*asynq.Client`，在 goroutine 内直接执行注册 handler，支持 `StopWithin(timeout)`（关停前等待在途任务、取消等待中的延迟/重试），并同样挂载 `onFinalFailure` 回调对齐死信终态回写行为。
- 并发限流：`container` 安装 `limiter.NewLocalLimiter()`（进程内计数信号量），对外暴露同一 `ModelConcurrencyLimiter` 接口。

## 6. 可观测性口径

在系统管理运行时看板中，指标被刻意区分为集群视图和实例视图，避免误判：

| 结构 | 关键字段与口径说明 |
|---|---|
| `QueueStat` | 队列 Name / Pool / Weight、Pending / Active / Scheduled / Retry / Archived、LatencyMs（最老待处理任务年龄）、MemoryUsageBytes |
| `WorkerServerStat` | 单个活跃 Asynq server 心跳（并发数、活跃数、队列权重），按副本聚合后得出真实集群总容量 |
| `limiter.RuntimeStat` | Active：Redis 模式下通过 ZCount 计算的集群级实时持有数（Lite 为进程本地）；Waiting：刻意为进程本地等待数（阻塞者驻留各应用进程内存，不写入 Redis） |
