# Tencent/WeKnora Upstream 实现方案文档（反向抽取）

> **分析基线**：`upstream/main` @ `291ca9f57b02317636063ce4cb7bcaf701b6af20`（2026-12-22 11:38:10 +0800）  
> **分析方式**：只读静态源码分析（通过 `git show` / `git ls-tree` / `git grep` 直接读取 `upstream/main`，**未**混入当前工作树与 fork 分支 `feat/pipeline-stages` 的本地修改）  
> **仓库规模**：总计 `6,879` 个文件；`internal/application/service/` 顶层 `698` 项（含 8 个子目录）、递归 `877` 个文件（非测试 `306` 个）；`internal/handler/` 递归 `358` 个文件  
> **迁移水位**：PostgreSQL `migrations/versioned/` 最新 `000147_wiki_page_contributions`；SQLite `migrations/sqlite/` 最新 `000061_wiki_page_contributions`

---

## 0. 一句话结论

WeKnora 是一个**多进程、分层、强 DI 的知识库 / RAG / Agent 平台**：Go 主服务（Gin + `uber/dig` + GORM + Asynq）+ Vue 3 前端 + Python 文档解析微服务（gRPC）+ 可插拔检索引擎 / Neo4j / 对象存储 / 沙箱 / IM / Embed / MCP，并保留无 Redis 的 **Lite 单进程模式**（SQLite + `sqlite-vec` + 进程内同步执行器 + 内嵌前端）。

---

## 1. 技术栈与关键依赖（`go.mod` / 前端）

| 领域 | 选型与版本（`upstream/main`） | 主要位置 |
|---|---|---|
| Go 语言 | `go 1.26.0` | `go.mod` |
| HTTP 框架 | `github.com/gin-gonic/gin v1.12.0` | `internal/router/router.go` |
| 依赖注入 | `go.uber.org/dig` | `internal/container/container.go` |
| ORM / 数据库 | `gorm.io/gorm` + PostgreSQL（ParadeDB BM25 + pgvector）/ SQLite + `sqlite-vec` | `internal/application/repository/` |
| 异步任务 / 缓存 | `github.com/hibiken/asynq v0.26.0` + `github.com/redis/go-redis/v9` | `internal/router/task.go`、`internal/stream/` |
| 认证 / 迁移 | `golang-jwt/jwt/v5 v5.3.1` + OIDC + `X-API-Key`；`golang-migrate/migrate/v4 v4.19.1` | `internal/middleware/auth.go`、`migrations/` |
| 图数据库 | `github.com/neo4j/neo4j-go-driver/v6 v6.0.0` | `internal/application/repository/retriever/neo4j/` |
| 数据分析 / SQL 防护 | `github.com/duckdb/duckdb-go/v2 v2.10502.0` + `github.com/pganalyze/pg_query_go/v6 v6.2.2` | `internal/application/service/chat_pipeline/data_analysis.go` |
| 协程池 / MCP / 观测 | `panjf2000/ants/v2 v2.12.0`、`mark3labs/mcp-go v1.1.1`、OpenTelemetry + Langfuse | `internal/mcpserver/`、`internal/tracing/langfuse/` |
| API 文档 | `swaggo/gin-swagger`（`docs/swagger.json` + 契约/同步测试） | `docs/` |
| 前端 / 桌面 | Vue 3 + TypeScript + Vite + TDesign + Pinia + vue-i18n；桌面端 Wails v2 | `frontend/`、`cmd/desktop/` |
| 文档解析 | Python + `grpcio` | `docreader/main.py` |

---

## 2. 架构总览与多进程拓扑

```mermaid
flowchart LR
    subgraph Clients["客户端与外部入口"]
        FE["Vue 3 前端 / Embed / Wails Desktop"]
        CLI["weknora CLI / Go SDK / 小程序"]
        IM["IM 回调 (9 类平台)"]
        MCPExt["外部 MCP 客户端 (/mcp/:endpoint_id)"]
        Ext["Chrome 扩展 (WebSocket ticket)"]
    end

    subgraph Core["Go 主服务 (cmd/server)"]
        HTTP["Gin HTTP/SSE 引擎\nMiddleware + RBAC + APIKeyGate"]
        Svc["Application Service 层\n(ChatPipeline / DocProcess / Wiki / Agent)"]
        DI["uber/dig 容器 + ResourceCleaner"]
        Workers["6 个独立 Asynq Server 池\n(或 Lite 同步执行器)"]
    end

    subgraph Deps["依赖服务与外围运行时"]
        DB["PostgreSQL (ParadeDB)\n或 SQLite + sqlite-vec"]
        Redis["Redis (Asynq / Stream / Lock / Limit)"]
        DocReader["Python DocReader (gRPC)"]
        Vec["可插拔检索引擎 (10 类)"]
        Neo4j["Neo4j 图库 (可选)"]
        Obj["对象存储 (8 类后端)"]
        SB["Sandbox (Docker / E2B / Cube / Host)"]
        LLM["LLM / Embedding / Rerank / VLM / ASR"]
    end

    FE & CLI & IM & MCPExt & Ext --> HTTP
    HTTP --> Svc
    DI -.-> HTTP & Svc & Workers
    Svc --> DB & Redis & Obj & Vec & Neo4j & SB & LLM
    Svc -->|Enqueue| Redis
    Redis -->|Dequeue| Workers
    Workers --> DocReader
    Workers --> DB & Obj & Vec & Neo4j & LLM
```

### 2.1 顶层目录职责

| 目录 | 职责 | 代表入口 |
|---|---|---|
| `cmd/` | 可执行入口：`cmd/server`（服务端）、`cmd/desktop`（Wails v2 桌面端）、`cmd/download` | `cmd/server/main.go` |
| `internal/` | Go 后端全部业务与基础设施实现 | `internal/container/container.go` |
| `docreader/` | Python gRPC 文档解析与图像预处理微服务 | `docreader/main.py`、`docreader/proto/docreader.proto` |
| `frontend/` | Vue 3 + Vite 前端（含独立 Embed 入口与 Wails JS 绑定） | `frontend/src/main.ts`、`frontend/src/embed-main.ts` |
| `cli/` / `client/` / `miniprogram/` | `weknora` CLI、Go SDK、微信小程序 | `client/knowledge.go` |
| `mcp-server/` | 独立 Python MCP Server | `mcp-server/weknora_mcp_server.py` |
| `migrations/` | `golang-migrate` 嵌入迁移（`versioned/`、`sqlite/`、`paradedb/`、`mysql/`） | `migrations/embed.go` |
| `config/` | `config.yaml`、`builtin_agents.yaml`、`agent_type_presets.yaml`、`builtin_models.yaml.example`、`models.json.example`、`prompt_templates/` | `config/` |
| `docker/` / `deploy/` / `helm/` | 镜像构建、裸机部署与 Kubernetes Chart | `docker/`、`deploy/`、`helm/` |
| `docs/` / `website-docs/` | Swagger、契约测试、专项设计文档（`docs/design/*.md`）与 VitePress 文档站 | `docs/design/` |
| `packages/` | 独立集成包（如 `packages/dsh-weknora`） | `packages/` |

### 2.2 后端四层结构与 `service/` 子模块分布

| 层 | 位置 | 职责 |
|---|---|---|
| Router / Middleware | `internal/router/`、`internal/middleware/` | 路由装配、认证、RBAC、API Key 网关、限流、日志、错误信封 |
| Handler | `internal/handler/`（递归 `358` 文件，含 `session/`、`dto/`） | DTO 校验/转换、调 Service、写响应 |
| Service | `internal/application/service/`（顶层 `698` 项、递归 `877` 文件、非测试 `306`） | 业务编排、流水线、事务、调度 Agent / 异步任务 |
| Repository | `internal/application/repository/` | GORM 数据访问；检索引擎实现位于 `repository/retriever/*` |
| 领域模型 / 接口 | `internal/types/`、`internal/types/interfaces/` | GORM 实体、枚举、context key、层间接口契约 |
| 基础设施 / 外围适配 | `internal/infrastructure/`、`internal/models/`、`internal/stream/`、`internal/sandbox/`、`internal/mcp/`、`internal/im/`、`internal/datasource/` | 外部系统协议与适配器 |

`internal/application/service/` 下的 8 个子目录规模（总文件数 / 非测试文件数）：

| 子目录 | 规模 | 职责 |
|---|---|---|
| `chat_pipeline/` | `66` / `27` | 对话 RAG 事件驱动插件（检索、重排、融合、数据分析、记忆召回、流式输出） |
| `memory/` | `40` / `12` | 长期记忆抽取、合并与管理 |
| `file/` | `30` / `15` | 8 类对象存储适配与 `resource_catalog` / `backend_scoped` 路由 |
| `metric/` | `17` / `9` | 评估与指标计算 |
| `retriever/` | `16` / `7` | 检索引擎服务包装与运行时分派 |
| `sandboxalloc/` | `9` / `5` | 沙箱实例分配与用户机器 GC |
| `credential/` | `8` / `3` | 凭据保险库管理 |
| `builtin_skills/` | `1` / `1` | 内置技能封装 |

---

## 3. 进程模型、启动引导与优雅退出

源码：`cmd/server/main.go`、`cmd/server/bootstrap.go`、`internal/container/container.go`。

### 3.1 启动阶段（Fail-Fast 与 Best-Effort 边界）

1. **环境变量加载**：`envfile.Load(handler.Edition == "lite")`。只有 Lite 构建会自动发现 `.env.lite`，避免标准二进制误读 Lite 默认配置；进程环境变量始终优先。
2. **日志与校验**：重新执行 `logger.ConfigureFromEnv()`；设置 Gin 模式；静默约 150 条路由逐行注册日志；执行 `runtime.ValidateStartupEnv()`——若 `SYSTEM_AES_KEY` 已设置但非法则直接 `os.Exit(1)`（**拒绝退化为明文落库**）。
3. **DI 容器装配**：`container.BuildContainer(runtime.GetContainer())` 使用 `uber/dig` 完成全量装配（见 §3.2）。
4. **一次性启动引导**：`runStartupBootstrap(c)` 为 best-effort（失败仅告警不阻断启动），包括 `TenantAPIKeyService.BackfillMissingKeyHashes`（历史哈希回填）与按 `WEKNORA_BOOTSTRAP_SYSTEM_ADMIN_EMAIL` 晋升首个系统管理员。
5. **HTTP 与后台循环启动**：
   - `http.Server` 显式**不设** `ReadTimeout` / `WriteTimeout`（保护大文件上传与长连接 SSE），仅设 `ReadHeaderTimeout: 10s`、`IdleTimeout: 120s`。
   - `listenWithRetry(addr, 10, 300ms)` 退避绑定端口。
   - 启动 `modelCatalogSvc.Start(bgCtx)` 与 `systemSettingSvc.SubscribeRedis(bgCtx)`（Redis Pub/Sub 热更新系统设置）。

### 3.2 容器装配与 `initDatabase` 关键动作

`internal/container/container.go` 按依赖顺序装配：核心基础设施（config / langfuse / db / file / redis / `ants` 池）→ 检索引擎注册表（`initRetrieveEngineRegistry`）→ 外部客户端（docreader gRPC、Ollama、Neo4j、DuckDB、StreamManager）→ Repository → Service（含 MCP Manager、事件总线、`approval.Gate`）→ 任务执行器 → `chat_pipeline` 插件 → Handler → IM 适配 / Router / Asynq 池，并挂载以下周期性维护协程（全部向 `ResourceCleaner` 注册停止钩子）：

- `TenantSkillReaper`
- `ForkSnapshotReaper`（6 小时）
- `AgentPromptReaper`（1 分钟，接管租约过期与超期挂起的 Agent Run）
- `UserMachineGC`（基于 Redis 锁跨副本单点扫描）
- `TemporaryDocumentCleanup`（10 分钟）
- `SessionSecretRetentionRunner`、`AuditLogRetentionRunner`

`initDatabase` 收尾动作：
- 按 `AUTO_MIGRATE != "false"` 自动执行嵌入式迁移（外部 DBA/initContainer 托管时可置 `false`）。
- 解析并回填历史知识库的 `__pending_env__` 存储后端哨兵值。
- `migrateLegacyStorageBackends(db)` 将旧版存储配置迁入 `storage_backends` 表。
- 执行可选的 `config/builtin_models.yaml` 声明式内置模型同步与 `syncSequences(db)` 序列校准。

**核心运行形态分叉（Redis 是否可用）**：
- **有 Redis**：注入 `router.NewAsyncqClient`（作为 `interfaces.TaskEnqueuer`）、启动 6 个独立 `asynq.Server` 池、使用 Redis 分布式并发闸门与 `RedisStreamManager`。
- **无 Redis（Lite）**：使用 `router.NewSyncTaskExecutor()`（进程内同步执行）、`NewNoopTaskInspector`、进程内信号量与 `MemoryStreamManager`。

### 3.3 双信号优雅退出

`cmd/server/main.go` 将 `cfg.Server.ShutdownTimeout` 切分为 `drainBudget` 与 `cleanupBudget`：
1. 首个终止信号 → 并行触发 `asynqCtrl.Stop()`（立刻停止从 Redis 拉取新任务），同时调用 `server.Shutdown(shutdownCtx)`（由 `Shutdown` 先关闭 listener，防止 `Serve` 报 accept error 提前 `Fatalf` 跳过清理）。
2. 第二个终止信号 → 立刻 `server.Close()` 强制关闭连接。
3. `bgCancel()` 停掉主进程后台循环 → `resourceCleaner.Cleanup(cleanupCtx)` 在独立预算内按 LIFO 释放资源（每个 Asynq 池 `asynqShutdownTimeout = 5s`，并行归还未完成任务至 Redis）。

---

## 4. 请求链路、中间件、RBAC 与 API Key 网关

源码：`internal/router/router.go`、`internal/router/rbac.go`、`internal/middleware/`。

### 4.1 路由装配顺序即安全语义

1. `gin.New()` + `MultipartFormCleanup` + `SetTrustedProxies`（默认仅信任回环与私网 CIDR，可用 `WEKNORA_TRUSTED_PROXIES` 覆盖，防止伪造 `X-Forwarded-For` 绕过限流）。
2. 全局中间件链：`cors` → `RequestID` → `Language` → `Logger` → `Recovery` → `ErrorHandler`。
3. 免认证端点：`GET /health`、非 release 模式下的 `/swagger/*`。
4. **认证之前**注册的公开入口：IM 回调（`/api/v1/im`）、Embed 公开页（`/api/v1/embed/:channel_id`）、内置 MCP Server 端点（`/mcp/:endpoint_id`，独立 Bearer Token）、短时 ticket WebSocket 等。
5. 全局认证中间件 `middleware.Auth(...)` → Langfuse / Audit → `v1 := r.Group("/api/v1")`。
6. `v1` 首道守卫：`rbacGuards.apiKeyAuthorizer.Middleware()`。
7. 注册全部 `Register*Routes`（含 KB 作用域文件代理、Message 作用域图片代理等）。
8. **启动期一致性自检**：`rbacGuards.assertAPIKeyPoliciesMatchRoutes(r)`——若某条已注册的 API Key 策略指向不存在的路由模板（路径拼错/漂移），启动直接 **panic**，杜绝“静默死策略导致所有 API Key 403”。
9. 若启用 `OperationDispatcher`，同步校验所有内置 Agent Operation 对应路由存在并绑定。

### 4.2 关键中间件清单（`internal/middleware/`）

| 中间件文件 | 核心行为 |
|---|---|
| `multipart_cleanup.go` | 请求结束自动清理 multipart 临时文件 |
| `language.go` | 解析语言偏好（用于提示词模板与错误文案） |
| `logger.go` | 请求/响应体上限 `10KB`（`maxBodySize = 1024 * 10`）；敏感 JSON 字段与 data URI base64 脱敏；跳过 `text/event-stream` SSE 响应体 |
| `recovery.go` / `error_handler.go` | 统一错误信封与异常兜底 |
| `auth_public_ratelimit.go` | 面向未认证邀请/注册端点的 IP 滑动窗口限流：**`30 次 / 60s / IP`**；生产通过 `PublicAuthRateLimitWithRedis` 跨副本共享，Redis 不可用时回退进程内窗口 |
| `embed_auth.go` | Embed 渠道鉴权与三级限流（单用户/IP 分钟级 + 渠道全局 `__global` 分钟级 + 24h 日级） |
| `mcp_endpoint_auth.go` | 内置 `/mcp/:endpoint_id` 端点 Bearer Token 校验与权限范围派生 |
| `ws_auth.go` | WebSocket 短时 ticket 换取已认证用户会话 |
| `auth.go` | 统一三态认证（JWT / `X-API-Key` SHA-256 哈希查表 / 白名单）与 `X-Tenant-ID` 跨空间切换校验 |
| `kb_access.go` | KB 三层访问解析（自有 / 组织共享 / 共享 Agent）及下游租户上下文绑定 |
| `rbac.go` / `access.go` | 角色阶梯与资源所有权校验 |
| `api_key_gate.go` | 机器主体声明式策略网关（默认 fail-closed） |
| `audit_provider.go` | 向 context 注入审计服务 |
| `asynqdl/` | Asynq 重试耗尽后落库 `task_dead_letters` |

### 4.3 双轨授权模型

WeKnora 刻意将**人类主体（JWT）**与**机器主体（`X-API-Key`）**的授权体系拆开：

| 维度 | JWT（人类主体） | API Key（机器主体） |
|---|---|---|
| 核心机制 | `rbacGuards`（角色 + 资源所有权 + KB 三层访问） | `APIKeyRouteAuthorizer` 声明式策略表 |
| 默认行为 | 按路由显式挂载守卫 | **Fail-Closed**：未登记策略的路由一律 `403` |
| 所有权语义 | `OwnedKBOrAdmin` / `OwnedAgentOrAdmin`：创建者且角色 ≥ Contributor 可改，其余需 Admin+ | 无“创建者”概念；按 `PlatformOnly` / `RequireFullAccess` / `Capabilities`（any-of）判定 |
| 租户/KB 边界 | 子资源沿参数回溯父 KB 的 `creator_id` 与共享关系 | Capability 不扩大可访问 KB 范围，仍由下游 `KBAccess` 守卫收口 |

---

## 5. 异步任务拓扑与并发治理

源码：`internal/types/task.go`、`internal/router/task.go`、`internal/models/limiter/governor.go`。

### 5.1 硬隔离的 6 个 Worker 池

每个池对应独立的 `asynq.Server` 实例，避免某类重负载把其他队列饿死；同时设立 `shared` 弹性池借用空闲算力：

| Worker 池 | 默认并发 | 订阅队列与权重 | 承载任务类型 |
|---|---:|---|---|
| `core` | 8 | `chat_attachment` (w=3), `default` (w=1) | `temporary_document:process`, `document:process`, `manual:process` |
| `postprocess` | 2 | `postprocess` (w=1) | `knowledge:post_process` |
| `enrichment` | 12 | `summary` (w=2), `multimodal` (w=1), `graph` (w=1), `question` (w=1), `memory` (w=1) | `summary:generation`, `datatable:summary`, `knowledge:auto_tag`, `kb:profile`, `image:multimodal`, `chunk:extract`, `question:generation`, `memory:extract` |
| `maintenance` | 4 | `sync` (w=2), `low` (w=1) | `datasource:sync`, `faq:import`, `kb:clone`, `index:delete`, `kb:delete`, `knowledge:list_delete`, `knowledge:list_reparse`, `knowledge:list_reembed`, `knowledge:move` |
| `shared` | 6 | 弹性消费 `core` + `enrichment` 各队列（`SharedWeight`） | 同上，保证固定保底之外可弹性借力 |
| `wiki` | 8 | `wiki` (w=1) | `wiki:ingest`, `wiki:finalize` |

> 注：`QueueMaintenance` 物理队列名刻意保留为 `"low"`，确保滚动升级期间仍可消费旧版本入队的任务。

### 5.2 关键可靠性与调度细节

- **统一 Redis 超时**：`WEKNORA_REDIS_OP_TIMEOUT_MS` 默认 `500ms`（`WriteTimeout = 2 × ReadTimeout`），吸收批上传与计数器 DECR 引发的队头拥塞。
- **定制重试退避**：`asynqRetryDelayFunc` 对 `service.ErrWikiIngestConcurrent` 返回固定 `15s` 退避（而非指数退避），匹配孤儿锁 TTL（≤60s），避免重启后卡死 7–10 分钟。
- **后台活动标记**：`backgroundTaskMiddleware` 在 context 注入 `types.WithBackgroundTask(ctx)` 与 `types.ModelActivity`（Wiki / Memory / Ingestion 归属），使并发闸门**只限流后台任务，不阻塞交互式对话**。
- **死信落库**：`asynqdl` 中间件在重试耗尽后写入 `task_dead_letters` 表。
- **Per-Model 并发闸门**（`internal/models/limiter/governor.go`）：共享单例，支持 `SetGlobalLimit` 热更新（不重启）；若 Redis / limiter 故障或 ctx 取消，采用 **fail-open** 返回 no-op release，保证永不永久死锁调用方。

---

## 6. 核心业务子系统实现方案

### 6.1 文档解析与入库流水线

源码：`docreader/proto/docreader.proto`、`docreader/main.py`、`internal/application/service/knowledge_process_config.go`、`internal/application/service/knowledge_process.go`、`internal/application/service/knowledge_post_process.go`。

```mermaid
stateDiagram-v2
    [*] --> pending: 上传文件/URL (202)
    pending --> processing: Worker Claim + DocReader ReadStream
    processing --> processing: 分块 + Embedding + 写检索索引\n(enable_status=enabled 立即可检索)
    processing --> completed: 无文本块且无多模态待办\n(清 error_message)
    processing --> finalizing: KnowledgePostProcess 计算\nexpectedSubtasks 并原子落盘
    finalizing --> finalizing: 子任务终态原子 DECR\npending_subtasks_count
    finalizing --> completed: 计数归零 (FinalizeSubtask)
    processing --> failed: 终态错误 (经 source replacement 守卫)
    processing --> cancelled: 用户取消 / 替换
    finalizing --> cancelled: 取消 (保留可取消性)
```

**关键实现不变量**：
1. **DocReader gRPC 契约与内存控制**：
   - 主通道使用服务端流式 `ReadStream`：首帧发送 `ReadStreamMeta`（markdown、metadata、`source_blocks` 源码定位 JSON），后续每帧发送一张 `ImageRef`（inline bytes），避免扫描件 PDF 数百张图触发 unary `RESOURCE_EXHAUSTED`。
   - 图片持久化权**完全收敛在 Go App**（proto `field 3` reserved），DocReader 仅返回解码后的字节流。
   - `PreprocessImage` 对拍照页做纠偏/裁边，不可纠偏时通过 `fallback_needed=true` 正常返回而非报错。
2. **配置合并语义**（`ResolveProcessConfig`）：以 KB 配置为基底叠加文档级 `process_overrides`；若文档显式指定新的 VLM endpoint/modelID，**不会**从 KB 继承旧凭据；`ImagePipelineID` 与 `ImagePipelineParams` 绑定为同一单元，避免参数错配；`GraphEnabled` 强制与 `ExtractConfig.Enabled` 取与。
3. **凭据视图隔离**：`Knowledge.MarshalJSON()` 调用 `WithDocumentOverrides()`（`internal/types/knowledge.go`），确保文档级覆盖参数在响应序列化时统一走受控视图，避免凭据字段泄露到 GET / search 载荷。
4. **检索可用性与终态解耦**（`finalizeIndexedKnowledgeState`）：文本块与向量落盘后立刻置 `enable_status = "enabled"` 使其立即可检索，但只要还存在多模态待办或文本富化任务，`parse_status` 就保持 `processing`——确保 `KnowledgePostProcessService` 是驱动 `processing → finalizing → completed` 的**唯一权威**。
5. **防旧任务覆盖新文件**：错误写回前通过 `updateKnowledgeUnlessSourceReplaced` 校验文件未被替换/取消，避免全行 `Save` 把新 `file_path` 回滚。
6. **PostProcess 扇出与计数一致性**：
   - 查询 `ChunkTypeText`、`ChunkTypeImageOCR`、`ChunkTypeImageCaption` 三类块（避免扫描件 PDF 图抽取丢掉 OCR/Caption）。
   - 问题生成按窗口批处理，仅针对纯文本且含可抽取内容的块，按 `StartAt` 排序保留前后文。
   - 提前精确计算 `expectedSubtasks = summary + questionBatches + wiki(1) + autoTag + graphChunks`，**先翻为 `finalizing` 再入队**；Wiki 也计为 1 个子任务，确保 Wiki 仍在生成时文档不会提前显示 `completed`。

### 6.2 对话 RAG 插件流水线与流管理

源码：`internal/application/service/chat_pipeline/chat_pipeline.go`、`internal/types/chat_manage.go`、`internal/application/service/chat_pipeline/search.go`、`rerank.go`、`internal/stream/factory.go`。

- **洋葱模型插件引擎**：`EventManager` 将监听同一 `EventType` 的 `Plugin` 串成 `next()` 调用链。支持通过 `PipelineBuilder` 动态组合阶段，并内置 5 套预设流水线（`chat`、`chat_stream`、`chat_history_stream`、`rag`、`rag_stream`）：
  ```text
  rag_stream:
    LOAD_HISTORY → QUERY_UNDERSTAND → CHUNK_SEARCH_PARALLEL
      → CHUNK_RERANK → CHUNK_MERGE → FILTER_TOP_K
      → DATA_ANALYSIS → INTO_CHAT_MESSAGE → CHAT_COMPLETION_STREAM
  ```
- **并发检索**（`PluginSearch`）：goroutine 并发执行 KB `SearchTargets` 检索与 Web Search，汇总结果。
- **重排优雅降级**（`PluginRerank`）：空候选、纯图片无文本查询、无模型 ID、模型加载失败时均记录 `RerankDiagnostics.Outcome` 并直接 `next()` 保留原始检索顺序，不阻断整轮对话。
- **跨实例 SSE 流管理**（`internal/stream/factory.go`）：`STREAM_MANAGER_TYPE` 未设置时只要存在 `redisClient` 或 `REDIS_ADDR` 即自动选用 Redis 模式（防止多副本静默退化到进程内内存）；流与 live-run key 默认 TTL `1h`，并在 `AppendEvent` / `GetEvents` / `/steer` 期间持续续期，支撑断线续传与运行中插话。

### 6.3 可插拔检索引擎与对象存储工厂

源码：`internal/types/interfaces/retriever.go`、`internal/container/engine_factory.go`、`internal/application/service/file/`。

- **统一契约**：`RetrieveEngine`（`EngineType` / `Retrieve` / `Support`）+ `RetrieveEngineRepository`（`Save` / `BatchSave` / `EstimateStorageSize` / 按 Chunk·Source·Knowledge 删除 / `CopyIndices` / 批量更新启用状态与标签）。
- **运行时动态工厂**：`EngineFactory` 闭合了 `db`、`cfg` 与 `auditSink`，按数据库 `vector_stores` 行在运行时构建引擎实例（而非启动期静态绑定单一引擎），支持 10 类检索/图实现：
  - 向量/混合检索：`postgres`（ParadeDB BM25 + pgvector）、`sqlite`（`sqlite-vec`）、`elasticsearch`（v7/v8 按探测版本自动分派）、`opensearch`（含审计 sink 与 k-NN 探测）、`qdrant`、`milvus`、`weaviate`、`doris`（MySQL 协议 + StreamLoad）、`tencentvectordb`。
  - 知识图谱：`neo4j`（Bolt v6）。
- **运行时 SSRF 兜底**：`validateRuntimeVectorStoreAddresses` 在工厂构建时再次校验外部地址，防止绕过 Handler 导入的脏记录造成 SSRF。
- **对象存储**：`internal/application/service/file/` 覆盖 `local`、`minio`、`cos`、`tos`、`s3`、`oss`、`ks3`、`obs` 共 8 类后端及 `backend_scoped` / `resource_catalog` 路由封装。

### 6.4 Wiki 入库可靠性设计

源码：`internal/application/service/wiki_ingest_deadline.go`、`wiki_ingest_map_checkpoint.go`、`wiki_ingest_hub.go`、`wiki_ingest_batch.go`、`migrations/versioned/000146*.up.sql`、`000147*.up.sql`、前端 `frontend/src/views/knowledge/wiki/WikiSourceNotes.vue`。

`upstream/main` 将 Wiki 入库设计为**带三层时间预算、细粒度 Map 检查点与 Hub 分区存储的可恢复批处理流水线**：

```mermaid
flowchart TD
    A["Trigger / FollowUp\n(QueueWiki, MaxRetry, Timeout)"] --> B["ClaimBatch (≤1000)\n按 claimLifetime 防孤儿锁"]
    B --> C["withWikiMapSteps\n仅 retry(attempt>1) 时加载快照"]
    C --> D["Map 阶段 (并行抽取/摘要/引用/去重)\n按 request_hash 独立写入 wiki_ingest_map_steps"]
    D --> E["Hub/Source 判断\n(Bytes≥64KB 或 Sources≥32 或已分片)"]
    E -->|小页面| F["常规重写"]
    E -->|大/多源 Hub 页| G["写入 wiki_page_contributions\n保持正文与修订历史轻量"]
    F & G --> H["wikiSettlementContext\n(独立 cleanup grace, 共享绝对 deadline)"]
    H --> I["更新计数 + scheduleFollowUp\n(有界接力 reserveFollowUpTasks)"]
```

- **三层时间预算**（`wiki_ingest_deadline.go`）：
  - `WikiIngestTimeout()`（`WEKNORA_WIKI_INGEST_TIMEOUT`，默认 `1h`，范围 `[1s, 24h]`，整秒截断对齐 Asynq）。
  - `wikiClaimLifetime() = max(wikiClaimStaleAfter, WikiIngestTimeout() + 30m)`。
  - `wikiWorkContext` 在真实投递截止时间内预留尾量；`wikiSettlementContext` 使用 `context.WithoutCancel(ctx)` 仅给收据发布与计数事务一段共享的绝对宽限期，但**保留显式 worker shutdown 取消**。
- **Map 阶段细粒度检查点**（表 `wiki_ingest_map_steps`，迁移 `000146`）：
  - 外键 `REFERENCES task_pending_ops(id) ON DELETE CASCADE`，取消即自动回收中间产物。
  - 主键 `(pending_op_id, source_attempt, request_hash)`；`request_hash = sha256(["wiki-map-v1", modelID, modelName, purpose, urls] + request)`，**包含原始图片映射 `urls`** 防止不同图片脱敏后碰撞。
  - 仅校验通过合法 JSON 与业务校验（`validWikiMapStep`）的结果才落库。
- **Hub 页防膨胀机制**（表 `wiki_page_contributions`，迁移 `000147`）：
  - 当页面 `ContributionVersion > 0`、`len(Content) >= 64KB`（`WEKNORA_WIKI_HUB_MAX_BYTES`）或来源数 `>= 32`（`WEKNORA_WIKI_HUB_MAX_SOURCES`）时，不再让 LLM 重写整页历史，而是将每篇来源的描述/引用增量写入 `wiki_page_contributions`，并折叠同一来源的 retract + addition；前端由 `WikiSourceNotes.vue` 呈现来源注释。
  - 因应用层使用软删，迁移 `000147` 配备触发器 `trg_wiki_drop_deleted_contributions` 在 `wiki_pages.deleted_at` 由 NULL 变非 NULL 时自动清理贡献行。
- **懒加载缓存与有界接力**：`newWikiBatchContext` 用 per-run 缓存替代旧版一次性全量拉取 `ListAllPages`；`followUpTriggerCount` 结合 `activeInflightSlots` 与 `reserveFollowUpTasks` 控制并发接力任务数，429 时单批延迟而不阻塞同 KB 其余批次。

### 6.5 ReAct Agent、上下文压缩与 HITL 挂起恢复

源码：`internal/agent/engine.go`、`internal/agent/suspend.go`、`internal/agent/hitl/`、`internal/agent/compaction/`、`internal/agent/collaboration/`、`internal/types/agent_prompt.go`。

- **无状态跨轮引擎**：`AgentEngine` 不持有跨轮内存缓存，每轮历史由调用方从 DB 重建（`LoadAgentHistory`）传入。
- **上下文管理与单次溢出恢复**：内置可校准 token 估算器（`rawEstimator` + `tokenCalibration`，根据连续请求的真实 provider usage 动态学习缩放系数），但任何 compaction 或 tool-result trim 会增加 `contextRewrites` 以跳过不具可比性的校准；每轮最多允许一次 `overflowRecovered` 压缩重试，防止死循环烧尽预算。
- **可恢复挂起快照**（`RunSnapshot` v1，`internal/agent/suspend.go`，落表 `agent_prompts` / `agent_run_suspensions`）：
  - **关键设计**：仅持久化 durable 值，**剥离请求局部句柄**（`chunk://N`、`doc://N`、`res://`、`msN`、`mtN`），恢复时保留原始 `Query` 重新渲染、工具参数保存解码后 JSON。
  - 完整记录 `CompletedSteps`、`PendingRound`（含 `BlockedIndex` 及尚未执行的后续调用）、`CollaborationDeliveries`（保持邮件边界语义 `BeforeStep` / `BeforeUsers`）、`TurnUsage`。
  - 不可恢复时通过 `ClosedSteps(reason)` 为未完成工具调用补齐失败结果，保证 LLM 所需的 “1 tool_call ↔ 1 tool_result” 转录不变量。
- **生态与自动化**：`internal/agent/approval/`（`ask_user`、权限授权 `grants`、MCP 风险分级、安全表单）、`internal/agent/policy/`（读写/探测/破坏性动作统一判权）、`internal/agent/operations/`（启动校验与路由绑定）、`internal/agent/skills/`（Progressive Disclosure 技能加载）、`internal/application/service/automation_*`（定时任务调度与站内通知）。

### 6.6 多模型协议层与治理

源码：`internal/models/api/*`、`internal/models/providers/*`、`internal/models/catalog/`、`internal/models/limiter/`、`internal/modelgov/`。

- **自研线格式协议层**（`internal/models/api/`）：统一封装 OpenAI Completions / Responses、Anthropic Messages、Google GenAI、OpenAI/Ark/DashScope/Google Embeddings、Cohere/DashScope/NIM/Pinecone/TEI Rerank、Images、Transcriptions、SSE 流组装与 `thinking_emitter`、重试与响应体限制。
- **厂商声明层**：`internal/models/providers/` 共 `34` 个非测试 `.go` 文件（**`31` 个厂商实现文件 + `3` 个基础设施文件 `builtin.go` / `compat.go` / `definition.go`**），叠加 `internal/models/catalog/data/`（`seed.json` / `models.generated.json` / `overrides.json`）驱动前端与运行时能力识别。
- **统一包装器**：chat / embedding / asr 均通过 `concurrency_wrapper`、`langfuse_wrapper`、`llm_debug_wrapper` 装饰器统一注入限流、追踪与调试日志。

### 6.7 沙箱、MCP Server、数据源、IM 与浏览器/Embed

- **沙箱体系**（`internal/sandbox/`）：定义 5 种类型：`docker`、`cube`（Tencent CubeSandbox MicroVM，envd `:49983`）、`e2b`（含 v2 模板分页回退与错误脱敏，`291ca9f57` 最新提交）、`host`（OS 强隔离，macOS Seatbelt / Windows restricted token，刻意不叫 `local`）、`disabled`。桌面镜像通过 websockify `:6080` + Basic Auth secret 文件隔离。
- **内置 MCP Server**（`internal/mcpserver/`）：对外暴露 `/mcp/:endpoint_id`（独立 Bearer Token），提供 `ask`、`retrieve`、`ingest`、`wiki` 等工具；同时管理端支持 MCP 服务 OAuth、凭据与动态 headers（含 `expected_updated_at` 乐观锁，409 刷新）。
- **数据源连接器**（`internal/datasource/connector/`，11 类）：`confluence`、`dingtalk`、`feishu`、`gitlab`、`ima`、`nextcloud`、`notion`、`rss`、`seafile`、`wecomdrive`、`yuque`；同步侧包含重放防护与文档原子替换（`datasource_replay_guard_test.go`、`knowledge_datasource_replace.go`）。
- **IM 适配**（`internal/im/`，9 类）：`dingtalk`、`feishu`、`mattermost`、`qqbot`、`slack`、`telegram`、`wechat`、`wecom`、`yunzhijia`，统一提供问答队列（`qaqueue`）、命令注册（`/clear`、`/help`、`/info`、`/search`、`/stop`）与流式分段输出。
- **Embed 与本地浏览器**：`internal/handler/embed_*.go`（publish token + Redis 三级限流）；`internal/browserskill/` 与 Chrome 扩展 WebSocket（ticket 换认证）。
- **前端结构**（`frontend/src/`）：按业务域划分 15 个视图目录（`agent`、`artifacts`、`auth`、`automation`、`chat`、`creatChat`、`dev`、`embed`、`integrations`、`knowledge`、`organization`、`platform`、`settings`、`system`、`toolbox`）。

---

## 7. 领域模型与数据迁移总览

核心 ER 关系（跨租户与权限隔离主线）：

- **租户与身份**：`TENANT ||--o{ USER`、`TENANT ||--o{ TENANT_MEMBER`、`USER ||--o{ TENANT_MEMBER`、`TENANT ||--o{ TENANT_API_KEY`（`tenant_id` 为空表示平台级 Key）、`TENANT ||--o{ AUDIT_LOG`。
- **知识资产**：`TENANT ||--o{ KNOWLEDGE_BASE`、`KNOWLEDGE_BASE ||--o{ KNOWLEDGE`、`KNOWLEDGE ||--o{ CHUNK`、`KNOWLEDGE_BASE ||--o| VECTOR_STORE`、`KNOWLEDGE_BASE ||--o| STORAGE_BACKEND`。
- **Wiki 与来源贡献**：`KNOWLEDGE_BASE ||--o{ WIKI_PAGE`、`KNOWLEDGE_BASE ||--o{ WIKI_FOLDER`、`WIKI_PAGE ||--o{ WIKI_PAGE_CONTRIBUTION`、`TASK_PENDING_OP ||--o{ WIKI_INGEST_MAP_STEP`。
- **数据源与会话**：`DATA_SOURCE ||--o{ SYNC_LOG`、`SESSION ||--o{ MESSAGE`、`MESSAGE }o--|| CUSTOM_AGENT`、`MESSAGE }o--|| MODEL`。
- **Agent 运行态与可靠性表**：`agent_prompts`、`agent_run_suspensions`、`task_dead_letters`、`session_secrets`（迁移 `000144`）、模型治理相关表（迁移 `000145`）。

迁移机制：PostgreSQL（`migrations/versioned/`，当前最新 `000147`）与 SQLite（`migrations/sqlite/`，当前最新 `000061`）双轨内嵌于二进制，通过 `AUTO_MIGRATE` 控制启动自动执行。

---

## 8. 安全边界与容错不变量汇总

| 层次 | 策略 | 源码证据 |
|---|---|---|
| 启动凭据加密 | **Fail-Fast**：`SYSTEM_AES_KEY` 非法直接退出，拒绝明文落库 | `cmd/server/main.go` |
| API Key 路由授权 | **Fail-Closed**：未声明策略一律 403；启动校验策略与路由一致性，不一致 panic | `internal/middleware/api_key_gate.go`、`internal/router/router.go` |
| 向量库动态地址 | **Fail-Closed**：运行时工厂二次 SSRF 校验 | `internal/container/engine_factory.go` |
| 代理 IP 信任 | 默认仅信任回环/私网 CIDR，可显式置空禁用 | `internal/router/router.go` |
| 日志脱敏与防膨胀 | 请求/响应体上限 10KB、脱敏敏感字段与 data URI base64、跳过 SSE | `internal/middleware/logger.go` |
| 公开邀请/注册限流 | **30 req / 60s / IP**，支持 Redis 多副本共享并回退本地 | `internal/middleware/auth_public_ratelimit.go` |
| 文档覆盖凭据视图 | `MarshalJSON` 经 `WithDocumentOverrides()` 过滤输出 | `internal/types/knowledge.go` |
| 后台模型并发限流 | **Fail-Open**：Redis / limiter 异常或取消时不永久阻塞调用方 | `internal/models/limiter/governor.go` |
| Rerank 异常 | **优雅降级**：记录诊断码后保留原始检索序 | `internal/application/service/chat_pipeline/rerank.go` |
| DocReader 拍照纠偏 | **正常回退**：不可纠偏返回 `fallback_needed=true` | `docreader/proto/docreader.proto` |
| 启动引导 / 后台 Reaper | **Best-Effort**：失败告警，不阻断主服务可用性 | `cmd/server/main.go`、`internal/container/container.go` |

---

## 9. 构建、测试与可复用资产

- **Makefile 主要目标**：`build` / `build-anydoc` / `anydoc-lib`、`test`、`model-catalog-{generate,check,diff}`、`migrate-{up,down,version,create,force,goto}`、`docs` / `docs-check` / `install-swagger`、`docker-build-{app,docreader,frontend,all}`、`build-images*`。
- **契约与同步测试**：Swagger 配备 `docs/swagger_contract_test.go` 与 `docs/swagger_sync_test.go`；前端包含 Vitest 用例。
- **适合 fork 复用的高价值资产**：
  1. 检索引擎注册表与运行时工厂（`internal/container/engine_factory.go` + `repository/retriever/*`）
  2. `chat_pipeline` 洋葱插件体系（`internal/application/service/chat_pipeline/`）
  3. Asynq 6 池拓扑 + Lite 同步执行器（`internal/router/task.go`、`internal/types/task.go`）
  4. Wiki 可恢复流水线（三层预算 / `wiki_ingest_map_steps` / `wiki_page_contributions`）
  5. 模型协议适配层与 31 家厂商目录（`internal/models/api/*`、`internal/models/providers/`）
  6. RBAC 双轨守卫与 Fail-Closed API Key 网关（`internal/router/rbac.go`、`internal/middleware/api_key_gate.go`）
  7. 数据源 connector 框架（`internal/datasource/connector/*`）
  8. `ResourceCleaner` 与双信号优雅退出（`internal/container/cleanup.go`、`cmd/server/main.go`）

---

## 10. 架构权衡、技术债与同步交叉点

### 结构性权衡与债务
1. **服务层扁平巨型化**：`internal/application/service/` 顶层 `698` 项、递归 `877` 个文件（非测试 `306`），模块边界高度依赖命名约定而非 Go package 边界。
2. **DI 装配复杂度高**：`uber/dig` + 大量 `dig.In` 结构体 + Redis / Lite / Desktop 条件分支，静态依赖图难直观追踪，装配错误集中在启动期 panic 暴露。
3. **多引擎组合测试面大**：10 类检索引擎 × 8 类对象存储 × 5 类沙箱 × 双套数据库（Postgres/SQLite），运行时工厂降低耦合但增加了配置组合失效面。
4. **文档漂移风险**：上游迭代快，合并前需以 `git show upstream/main:...` 复核关键契约与迁移编号。

### 与 fork 合并时的关键交叉点
- **迁移编号**：upstream 当前停在 `versioned/000147` 与 `sqlite/000061`；后续同步需重点核对 fork 新增迁移（尤其是已应用的旧库碰撞与幂等性规则）。
- **高频演进热区**：`wiki_ingest*`、`knowledge_process*`、`internal/sandbox/*`、`internal/models/api/*`、`docker-compose.yml`（本地定制必须收口到 `docker-compose.override.yml`）。

---

## 11. 分析边界与未覆盖项

- 本分析仅针对 `upstream/main`（`291ca9f57`）执行只读静态检查，未构建二进制、未运行单元测试或集成测试。
- 未逐行通读全部 `6,879` 个文件（尤其未逐个展开 11 个 datasource connector、9 个 IM 适配器、10 个 retriever 内部 SQL/DSL 细节及全部 Vue 组件）。
- 所有涉及运行时表现的描述均源自代码契约与控制流；上游后续更新后需重新核验对应源码路径。
