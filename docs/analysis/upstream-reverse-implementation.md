# upstream 反向代码实现文档（Tencent/WeKnora）

- 任务：T-20261222-003
- 对象：`upstream` remote，`https://github.com/Tencent/WeKnora.git`，`upstream/main` = `291ca9f57`（2026-12-22 11:38:10 +0800）
- 方法：只读静态分析。以 `git show upstream/main:<path>`、`git ls-tree`、`git grep` 读取源码与仓库自带架构文档交叉验证；未在 222 上构建/运行。
- 证据约定：文件路径均相对于 `upstream/main` 根目录；结论区分“事实 / 推断 / 未知”。
- 范围说明：仓库约 6,879 个文件，本文不逐文件穷举，按模块抽取“实现结构、入口、数据流、依赖、风险点”，并给出可复核的文件证据。

## 0. 一句话结论

WeKnora 是一个**多进程、分层、强 DI 的知识库/RAG/Agent 平台**：Go 主服务（Gin + dig + GORM + Asynq）+ Vue3 前端 + Python 文档解析微服务（gRPC）+ 可选向量库/Neo4j/对象存储/沙箱/IM/Embed/MCP。后端是“Handler → Service → Repository”四层，通过 `internal/container` 用 uber/dig 装配；异步任务基于 Redis/Asynq；检索引擎可插拔（pgvector/ES/Qdrant/Milvus/Weaviate/Doris/OpenSearch/TencentVectorDB/sqlite/neo4j）。

## 1. 技术栈（事实）

- 后端：Go `go 1.26.0`（`go.mod`）
- HTTP：`github.com/gin-gonic/gin` v1.12.0（`internal/router/router.go`）
- DI：`go.uber.org/dig`（`internal/container/container.go`）
- ORM：`gorm.io/gorm` + postgres/sqlite driver；SQLite 附带 `sqlite-vec`
- 异步任务：`github.com/hibiken/asynq` v0.26.0（Redis）
- 缓存/流：`github.com/redis/go-redis/v9`
- 认证：`golang-jwt/jwt/v5` + OIDC + `X-API-Key`
- 迁移：`golang-migrate/migrate/v4`，`migrations/versioned/*.up.sql`
- 可观测：OpenTelemetry + Langfuse（`internal/tracing/langfuse`）
- gRPC：`google.golang.org/grpc`，调用 docreader
- LLM 接入：自研协议层 `internal/models/api/*`（OpenAI/Anthropic/Gemini/DashScope 等线格式），Ollama，腾讯云 LKE
- 向量检索：pgvector、ES v7/v8、OpenSearch、Qdrant、Milvus、Weaviate、Doris、腾讯云 VectorDB、sqlite-vec
- 知识图谱：`neo4j-go-driver/v6`
- 数据分析：DuckDB + `pg_query_go` 校验
- 协程池：`panjf2000/ants/v2`
- MCP：`mark3labs/mcp-go`
- 前端：Vue 3 + TypeScript + Vite + TDesign + Pinia + vue-i18n（`website-docs/02-architecture/01-overview.md`）
- 文档解析：Python + grpcio（`docreader/main.py`）
- 桌面：`cmd/desktop` 基于 Wails v2
- API 文档：`swaggo/gin-swagger`（`docs/swagger.json`）

## 2. 顶层目录与模块职责（事实）

| 目录 | 职责 | 关键证据 |
|---|---|---|
| `cmd/` | 可执行入口：`cmd/server`（主服务）、`cmd/desktop`（Wails 桌面）、`cmd/download`（辅助） | `cmd/server/main.go`、`cmd/desktop/main.go` |
| `internal/` | Go 后端全部业务代码：handler / service / repository / container / router / middleware / types / agent / im / mcp / stream / sandbox / models / infrastructure 等 | `internal/container/container.go` |
| `frontend/` | Vue3 + Vite 前端，NGINX 托管，Lite 模式内嵌 | `website-docs/02-architecture/01-overview.md` |
| `docreader/` | Python gRPC 文档解析微服务 | `docreader/main.py` |
| `cli/` | `weknora` CLI：知识库/文档/检索/会话/智能体/模型/MCP/技能 | `website-docs/05-clients/02-cli.md` |
| `client/` | Go SDK | `client/` |
| `mcp-server/` | Python MCP Server | `mcp-server/weknora_mcp_server.py` |
| `miniprogram/` | 微信小程序客户端 | `miniprogram/` |
| `migrations/` | golang-migrate：`versioned/`（Postgres）、`sqlite/`、`paradedb/`、`mysql/` | `migrations/versioned/` |
| `config/` | 运行配置：`config.yaml`、`builtin_agents.yaml`、`agent_type_presets.yaml`、`builtin_models.yaml.example`、`prompt_templates/` | `config/` |
| `docker/`、`deploy/`、`helm/` | 镜像构建、裸机部署、K8s Chart | `docker/`、`deploy/`、`helm/` |
| `docs/`、`website-docs/` | 仓库自带架构/开发文档与 VitePress 站点 | `website-docs/02-architecture/` |
| `packages/` | 独立集成包（如 `packages/dsh-weknora`） | `packages/` |

### 后端内部模块规模（事实）

- `internal/application/service`：约 690 个文件（扁平 + 子目录）；主要子目录：
  - `chat_pipeline/`（约 66）：聊天流水线插件（Search / Rerank / WebFetch / Merge / DataAnalysis / QueryUnderstand / LoadHistory / ChatCompletionStream 等）
  - `memory/`（约 40）：记忆抽取/管理
  - `file/`（约 30）：文件传输
  - `metric/`（约 17）：指标
  - `retriever/`（约 16）：检索服务
  - `credential/`（约 8）：凭据保险库
  - `sandboxalloc/`（约 9）：沙箱分配
- `internal/handler`：约 244 个扁平文件 + `session/`（约 99）+ `dto/`（约 15）
- `internal/router`：约 62 个文件，含路由注册与任务/Inspector
- `internal/types`：约 26+ 个 GORM 实体与接口（`types/interfaces` 集中声明）
- `internal/container`：DI 装配、数据库/Redis/检索引擎工厂、沙箱、清理
- `internal/sandbox`、`internal/agent`、`internal/im`、`internal/mcp`、`internal/mcpserver`、`internal/stream`、`internal/models`、`internal/infrastructure`、`internal/datasource`

## 3. 进程模型与启动（事实）

入口 `cmd/server/main.go`：

1. `envfile.Load` 加载 `.env`（Lite 模式才自动发现 `.env.lite`）
2. `logger.ConfigureFromEnv`、`gin.SetMode`
3. `runtime.SilenceGinRouteSpam`、`LogStartupEnv`、`ValidateStartupEnv`（拒绝无效 `SYSTEM_AES_KEY`）
4. `container.BuildContainer(runtime.GetContainer())` 构建 dig 容器
5. `runStartupBootstrap(c)` 一次性引导（best-effort）：
   - `TenantAPIKeyService.BackfillMissingKeyHashes`（迁移 000065 遗留哈希回填）
   - `bootstrapSystemAdmin`：当部署尚无系统管理员时，把 `WEKNORA_BOOTSTRAP_SYSTEM_ADMIN_EMAIL` 指定用户晋升为超管（幂等、失败不阻断）
6. `c.Invoke(...)` 启动 HTTP server + 后台循环：
   - `http.Server{Handler: httpRouter, ReadHeaderTimeout: 10s, IdleTimeout: 120s}`（不设 Read/WriteTimeout 以支持大上传和 SSE）
   - `listenWithRetry(addr, 10, 300ms)` 指数退避
   - `modelCatalogSvc.Start`、`systemSettingSvc.SubscribeRedis`
   - 信号量：第一信号 `server.Shutdown`（先关 listener，再排空，排空预算 = `ShutdownTimeout-5s`）；第二信号强制 `server.Close`
   - `resourceCleaner.Cleanup`（LIFO 关闭 DB/Redis/池等）

`cmd/server/bootstrap.go` 的引导是 best-effort，任何失败只告警不退出。

## 4. 请求链路、路由与中间件（事实）

### 4.1 路由装配顺序（`internal/router/router.go`）

`NewRouter(RouterParams)` 中 `RouterParams` 是 `dig.In` 结构体，一次性注入约 60 个 Handler/Service。装配顺序即安全语义：

1. `gin.New()` + `MultipartFormCleanup`（请求结束删除 multipart 临时文件）+ `SetTrustedProxies`（默认仅信任回环/私网，防伪造 XFF 绕过限流）
2. 全局中间件链：`cors` → `RequestID` → `Language` → `Logger` → `Recovery` → `ErrorHandler`
3. 免认证端点：`GET /health`；非 release 模式挂 `/swagger/*`
4. Embed 页面 CSP 中间件；Lite 内嵌前端
5. **认证之前**注册的公开路由：IM 回调（`/api/v1/im`）、Embed 公开页（`/api/v1/embed/:channel_id`）、内置 MCP Server（`/mcp/:endpoint_id`）、短时效能力 URL、桌面/浏览器 WebSocket 用短时 ticket
6. `middleware.Auth(...)` 全局认证
7. 需认证的代理路由、presigned 文件、Langfuse trace、`AuditServiceProvider`
8. `v1 := r.Group("/api/v1")` → `rbacGuards.apiKeyAuthorizer.Middleware()` → 约 30 个 `RegisterXxxRoutes`
9. 收尾自检 `rbacGuards.assertAPIKeyPoliciesMatchRoutes(r)`：声明的 API Key 策略若指向不存在路由，启动 panic（避免死策略）

### 4.2 中间件清单（`internal/middleware/`，按请求经过顺序）

- `MultipartFormCleanup()`
- `cors.New`
- `RequestID()`：复用/生成 `X-Request-ID`
- `Language()`：`WEKNORA_LANGUAGE` > `Accept-Language` > `zh-CN`
- `Logger()`：脱敏 token、截断 base64、跳过 SSE、单条上限 10KB
- `Recovery()`、`ErrorHandler()`：统一 `{success:false,error:{code,message,details}}`
- `EmbedAuth(...)`：publish token + Redis 三级限流
- `MCPEndpointAuth(...)`：端点 Bearer Token + 权限范围派生
- `AttachAuthenticatedUser(...)`：WebSocket ticket → Auth 会话
- `PublicAuthRateLimit()`：邀请/注册路由进程内滑动窗口 30s/30IP
- `Auth(...)`：三态 JWT / API Key / 白名单；`X-Tenant-ID` 切租户（三层校验）；写 context
- `langfuse.GinMiddleware()`
- `AuditServiceProvider()`
- `APIKeyRouteAuthorizer.Middleware()`：API Key 网关，未声明路由默认拒绝，JWT 透传
- `RequireRole(min)`、`RequireOwnershipOrRole(min, creatorLookup)`
- `RequireCrossTenantAccess()`、`RequirePathTenantMatch()`
- `RequireKBAccess(resolver, perm, ...)`：KB 三层访问解析（自有 / 组织共享 / 共享 Agent），并改写 context 的 TenantID 使下游落到正确租户
- `asynqdl.Middleware()`：重试耗尽写 `task_dead_letters`

### 4.3 RBAC（`internal/router/rbac.go`）

- 角色守卫：`Viewer/Contributor/Admin/Owner/AdminOrSystemAdmin/SystemAdmin`（owner=40 > admin=30 > contributor=20 > viewer=10）
- 所有权守卫：`OwnedKBOrAdmin`、`OwnedAgentOrAdmin`、`OwnedKnowledgeKBOrAdmin` 等，子资源沿 URL 参数回溯 KB 创建者
- KB 三层访问：`KBAccessRead|Write(param)` 及 `FromKnowledgeIDParam`/`FromChunkIDParam` 变体
- 租户边界：`CrossTenant()`、`PathTenantMatch()`
- API Key 策略：`apiKeyGroup` 写 `(method, fullPath) → policy`；未注册策略 fail-closed
- 收尾自检：启动期校验策略与路由一致，不一致即 panic
- `cfg.Tenant.EnableRBAC` 关闭时仅记“本应拒绝”日志后放行（灰度期）

## 5. 分层架构与依赖注入（事实）

### 5.1 四层结构

| 层 | 位置 | 职责 |
|---|---|---|
| Router/Middleware | `internal/router/`、`internal/middleware/` | 路由、认证、RBAC、限流、日志、错误信封 |
| Handler | `internal/handler/`（会话在 `internal/handler/session/`） | DTO 校验/转换、调 Service、写响应，无业务逻辑 |
| Service | `internal/application/service/`（约 160+ 文件） | 业务编排、chat_pipeline、事务、调用 Agent/任务 |
| Repository | `internal/application/repository/`（约 60 文件） | GORM 数据访问；检索引擎实现在 `repository/retriever/{postgres,elasticsearch,qdrant,milvus,weaviate,doris,opensearch,tencentvectordb,sqlite,neo4j}` |
| 领域模型 | `internal/types/` | GORM 实体、枚举、context key、接口（`types/interfaces`） |
| 基础设施 | `internal/infrastructure/`、`internal/models/`、`internal/stream/`、`internal/sandbox/`、`internal/mcp/`、`internal/im/` | 外部系统适配 |

层间只依赖 `internal/types/interfaces/` 接口；DI 在启动时绑定。

### 5.2 容器装配（`internal/container/container.go`）

九个阶段（源码有对应日志）：

1. 核心基础设施：config / langfuse / db / file / redis / ants 池；注册 DB/Redis/Langfuse/池的 cleanup（LIFO）
2. 检索引擎注册表 `initRetrieveEngineRegistry`
3. 外部客户端：docreader gRPC、Ollama、Neo4j、StreamManager、DuckDB
4. Repository 层（30+）
5. Service 层（50+，含 MCP Manager、事件总线、Agent 审批闸门 `approval.Gate`）
6. 任务执行器条件装配（关键分支）
7. chat_pipeline 插件（自注册 EventManager）
8. Handler 层（40+）
9. IM 适配、Router、Asynq server 启动

关键条件分支：**Redis 有无决定运行形态**

- 有 Redis：`NewAsyncqClient`（`TaskEnqueuer`）+ 6 个 Asynq server（`coreAsynqServer`/`postProcessAsynqServer`/`enrichmentAsynqServer`/`maintenanceAsynqServer`/`sharedAsynqServer`/`wikiAsynqServer`）+ `AsynqInspector` + 分布式 per-model 并发闸门
- 无 Redis：`NewSyncTaskExecutor`（Lite 进程内同步）+ `NewNoopTaskInspector` + 进程内信号量

队列拓扑定义在 `internal/types/task.go`（default、chat_attachment、postprocess、summary、multimodal、graph、question、memory、sync、low/maintenance、wiki 等）。

### 5.3 资源清理与工厂

- `ResourceCleaner`（`internal/container/cleanup.go`）：`RegisterWithName(name, fn)` 注册析构，退出统一 `Cleanup(ctx)`
- `EngineFactory`（`internal/container/engine_factory.go`）：按 `vector_stores` 表行运行时创建引擎实例（`createQdrantEngine`/`createMilvusEngine`/`createDorisEngine`/`createOpenSearchEngine` 等），而非启动期静态绑定单一引擎
- `initDatabase`：建连 + golang-migrate 自动迁移（`AUTO_MIGRATE`，失败仅告警不阻断）+ `__pending_env__` 回填 + 遗留 StorageBackend 迁移 + 序列同步 + Lite pending 任务复位 + `config/builtin_models.yaml` UPSERT；SQLite 时 `SetMaxOpenConns(1)` 串行化

## 6. 领域模型总览（事实，来自 `website-docs/02-architecture/02-backend-design.md` 与 `internal/types`）

核心 ER 关系：

- `TENANT ||--o{ USER`（`users.tenant_id`）
- `TENANT ||--o{ TENANT_MEMBER`，`USER ||--o{ TENANT_MEMBER`（用户加入多个空间）
- `TENANT ||--o{ TENANT_API_KEY`（`tenant_id` 为空为平台级）
- `TENANT ||--o{ KNOWLEDGE_BASE`，`KNOWLEDGE_BASE ||--o{ KNOWLEDGE`，`KNOWLEDGE ||--o{ CHUNK`
- `KNOWLEDGE_BASE ||--o| VECTOR_STORE`，`KNOWLEDGE_BASE ||--o| STORAGE_BACKEND`
- `KNOWLEDGE_BASE ||--o{ WIKI_PAGE`，`KNOWLEDGE_BASE ||--o{ WIKI_FOLDER`
- `DATA_SOURCE ||--o{ SYNC_LOG`
- `SESSION ||--o{ MESSAGE`，`MESSAGE }o--|| CUSTOM_AGENT`，`MESSAGE }o--|| MODEL`
- `TENANT ||--o{ MODEL`，`TENANT ||--o{ CUSTOM_AGENT`，`TENANT ||--o{ VECTOR_STORE`，`TENANT ||--o{ STORAGE_BACKEND`，`TENANT ||--o{ DATA_SOURCE`，`TENANT ||--o{ SESSION`，`TENANT ||--o{ AUDIT_LOG`（tenant_id=0 系统级）

`internal/types` 约 26+ 个 GORM 实体；`Knowledge` 的 metadata 承载 `process_overrides`（含 `_explicit` 标记区分用户显式覆盖与上传表单默认），读写时有 `WithDocumentOverrides()` 视图避免把 VLM 凭据泄露到 GET/search 载荷。

## 7. 关键业务实现（事实 + 推断）

### 7.1 文档上传与解析入库（事实，文档链路）

链路：`POST /api/v1/knowledge-bases/:id/knowledge/file` → Handler → `KnowledgeHandler.CreateKnowledgeFromFile` → `KnowledgeService` 写 `knowledge`（parse_status=pending）+ 落盘/对象存储 → `Enqueue(TypeDocumentProcess, queue=default)` → 202 返回 `knowledge_id`。

Worker：gRPC `ReadStream` 向 docreader 拿 Markdown/图片 → 分块（parent-child/heading）→ 批量 Embedding（受 per-model 并发闸门约束）→ 写向量 + BM25 → `parse_status=finalizing` → Enqueue 富化子任务（summary/question/graph）→ 回写完成，`PendingSubtasksCount=0` → `parse_status=completed`。

证据：`internal/handler/knowledge.go`、`internal/application/service/knowledge_process*.go`、`internal/application/service/extract.go`、`internal/application/service/chunk*.go`、`internal/router/knowledge_task_cleanup.go`。

### 7.2 会话与聊天（事实）

- `POST /api/v1/knowledge-chat/:session_id`、`agent-chat`：SSE 流
- Handler → `SessionService` → `chat_pipeline/` 插件流水线
- 插件（推断自 `internal/application/service/chat_pipeline` 文件与文档）：query 理解 → 并行检索 → rerank → 合并 → Prompt 组装 → LLM 流式补全
- Stream Manager（`internal/stream`，Redis/内存）推 token，跨实例断线续传

证据：`internal/handler/session/`、`internal/application/service/session.go`、`internal/application/service/chat_pipeline/`。

### 7.3 Wiki（事实 + 推断）

- 页面、文件夹、贡献（`wiki_page_contributions`）、Map 步骤 checkpoint、deadline、hub 预算
- 新增文件（upstream 当前）：`internal/application/repository/wiki_ingest_map.go`、`wiki_page_contributions.go`、`internal/application/service/wiki_ingest_deadline.go`、`wiki_ingest_hub.go`、`wiki_ingest_limits.go`、`wiki_ingest_map_checkpoint.go`
- 迁移：`000146_wiki_ingest_map_steps`、`000147_wiki_page_contributions`
- 前端：`frontend/src/views/knowledge/wiki/WikiSourceNotes.vue`

推断：Wiki 入库是“Map（抽取）→ Reduce（汇总）”的可恢复流水线，检查点按 Map 步骤粒度持久化，避免 LLM 调用期间持锁。

### 7.4 Agent（事实 + 推断）

- `internal/agent/`：operations、approval、hitl、policy、tools、compaction
- 运行态：`agent_prompts`、`agent_run_suspensions`（可恢复人工交互）、`agent_grants`（有范围授权）、`agent_collaborations`（子智能体状态）
- 自动化：`internal/application/service/automation_*` 维护任务计划/运行/站内通知；调度器以任务所有者身份启动助手会话
- 权限：`internal/agent/policy` 统一判断读取/探测/写入/破坏性操作

证据：`internal/agent/`、`internal/application/service/agent_*`、`internal/application/service/automation_*`。

### 7.5 数据源与同步（事实 + 推断）

- `internal/datasource/` 含 connector：feishu / notion / confluence / dingtalk / gitlab / nextcloud / seafile / rss / wecomdrive / yuque / ima
- 同步状态：ack/retry/cancel/replay-guard/resume，按数据源原子替换（`datasource_atomic_replace`）
- 任务：`internal/router/sync_task*.go`、`internal/application/service/datasource_service`

### 7.6 MCP（事实）

- 内置 MCP Server：`internal/mcpserver/` + `internal/router/routes_mcp_endpoint.go`，端点 `/mcp/:endpoint_id`，每端点独立 Bearer Token
- MCP 管理：`internal/handler/mcp_*.go`（service / credentials / oauth / metadata / dynamic headers）
- Python MCP Server：`mcp-server/weknora_mcp_server.py`

### 7.7 沙箱（事实 + 推断）

- `internal/sandbox/`：Docker / E2B / Cube 后端，tenant_config、idle sweeper、远程客户端
- 按空间沙箱配置；Docker 后端默认关闭（`WEKNORA_SANDBOX_DOCKER_ENABLED=false`），上限 `WEKNORA_SANDBOX_DOCKER_MAX_CONTAINERS`
- 会话执行、技能安装、文件产物；创建锁仅在单应用进程内生效

### 7.8 模型系统（事实 + 推断）

- `internal/models/`：chat / embedding / rerank / vlm / limiter / runtime / providers
- 协议适配：`internal/models/api/*`（openai / anthropicmessages / googlegenai / openaicompletions / openairesponses / images / options）
- 模型治理：`internal/modelgov/`、`internal/handler/model_governance.go`
- 31 家厂商由 `internal/models/providers` 声明；配置叠加 `config/models.json`

### 7.9 IM / Embed / 浏览器（事实 + 推断）

- IM：`internal/im/`（dingtalk / feishu / mattermost / qqbot / slack / telegram / wechat / wecom / yunzhijia）
- Embed：`internal/handler/embed_*.go`，渠道 publish token + Redis 三级限流
- 本机浏览器：`internal/browserskill/`、Chrome 扩展 WebSocket（`/api/v1/local-browser/*`），ticket 换认证

## 8. 数据访问与多引擎检索（事实）

- 主库：PostgreSQL（ParadeDB 发行版自带 BM25 + pgvector），GORM
- Lite：SQLite + `sqlite-vec`
- 检索引擎实现：`internal/application/repository/retriever/{postgres,elasticsearch,v7,v8,qdrant,milvus,weaviate,doris,opensearch,tencentvectordb,sqlite,neo4j}`
- 运行时工厂：`internal/container/engine_factory.go` 按 `vector_stores.EngineType` 分派
- 对象存储：local / MinIO / COS / TOS / S3 / OSS / KS3 / OBS
- 知识图谱：Neo4j（Bolt）

## 9. 异步任务模型（事实）

- 队列：Asynq（Redis）或 Lite 进程内同步
- 6 个 worker 池：`core` / `postProcess` / `enrichment` / `maintenance` / `shared` / `wiki`
- 队列定义：`internal/types/task.go`
- 死信：`task_dead_letters` 表 + `asynqdl.Middleware`
- Inspector：`internal/router/task_inspector*.go`

## 10. 测试与构建（事实）

- Makefile：`build`（`go build -o $(BINARY_NAME) $(MAIN_PATH)`）、`test`、`lint`、`build-prod`、`build-anydoc`、`migrate-up/down/version/create/force/goto`、`model-catalog-*`、`dev-*`、`docker-build-*`
- 测试分布（抽样）：`internal/application/service` 约 200+ 测试文件；`internal/router` 约 40；`internal/handler` 大量 `*_test.go`
- Swagger：`docs/swagger.json` + `docs/swagger.yaml` + `docs/swagger_contract_test.go` + `docs/swagger_sync_test.go`
- 前端：`frontend/package.json` + Vitest（如 `KnowledgeBase.test.ts`）

## 11. 复用资产与可迁移点（推断）

适合迁移到 fork 的高价值实现：

1. 检索引擎注册表与运行时工厂（`internal/container/engine_factory.go` + `repository/retriever/*`）
2. chat_pipeline 插件体系（`internal/application/service/chat_pipeline`）
3. Asynq 6 池拓扑与 Lite 同步执行器（`internal/router/*asynq*`、`internal/types/task.go`）
4. Wiki 可恢复流水线（deadline / map checkpoint / hub / contributions）
5. 模型协议适配与多厂商目录（`internal/models/api/*`、`internal/models/providers`）
6. RBAC 与 API Key 网关（`internal/router/rbac.go`、`internal/middleware/api_key_gate.go`）
7. 数据源 connector 框架（`internal/datasource/connector/*`）
8. 资源清理与优雅退出（`internal/container/cleanup.go`、`cmd/server/main.go`）

## 12. 技术债务与风险（推断 + 事实）

### 事实

- `internal/application/service` 文件数约 690，扁平为主，单文件职责边界需逐文件确认
- `internal/handler` 约 244 扁平文件 + 两个子目录，命名以功能+操作散列
- `docker-compose.yml` 是 tracked 文件，上游每次都会改（含环境变量）；fork 本地定制必须在 override 处理，否则合并必冲突
- 迁移文件持续增长（`migrations/versioned/0001xx`），编号与 fork 的迁移区间可能交叉

### 风险

1. **服务层巨型化**：约 690 个 service 文件，模块边界靠命名约定，重构成本高
2. **DI 装配复杂**：`dig` + 条件分支（Redis 有无、Lite/桌面/服务端）使启动期故障定位困难；装配错误直接 panic
3. **多引擎/多存储组合爆炸**：运行时工厂 + 配置驱动，组合错误只能在运行期暴露
4. **上游同步频繁**：`upstream/main` 迭代快（48 个提交/3 天），fork 需定期三方合并，重点冲突区是 `wiki_ingest*`、`knowledge_process*`、`types/knowledge*`、`sandbox/*`、迁移编号、compose
5. **安全面大**：CORS `*`、embed/MCP 公开端点、API Key fail-closed、SSRF 白名单、trusted proxies——迁移时不能弱化这些守卫

## 13. 未知项

- 未逐文件阅读全部 690 个 service 文件，模块职责以文件命名与目录结构推断
- 未运行构建/测试，无法确认编译与运行时行为
- 未验证多引擎组合的实际可用性
- 未审查每个 connector 与 IM 平台的具体实现细节

## 14. 分析限制

- 静态分析 only；未在 222 上构建、部署或测试
- 未追踪完整调用链，仅覆盖主链路与代表性模块
- 行数为 `git ls-tree` 文件计数与 `git diff --numstat` 抽样，不等同业务代码规模
- 本报告以 `upstream/main = 291ca9f57` 为基线，后续上游更新后需重新抽取
