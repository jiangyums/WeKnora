# origin 与 upstream 代码结构差异分析

- 任务：T-20261222-002
- 分析对象：`origin`（https://github.com/jiangyums/WeKnora.git）与 `upstream`（https://github.com/Tencent/WeKnora.git）
- 分析时间：2026-12-22
- 分析方式：只读静态分析；已执行 `git fetch origin`、`git fetch upstream`
- 分析限制：未在 192.168.6.222 执行构建或测试；未逐文件审查全部 diff；不对运行时行为作结论

## 0. 结论摘要

1. **`origin/main` 不是 fork 的活跃代码**：它与 `upstream/main` 没有独有提交，只是落后 48 个提交的旧快照。
2. **`origin/main -> upstream/main` 的结构变化是“增量式”的**：243 个文件变化，204 修改、39 新增、0 删除；顶层目录完全一致，没有包/目录重组。
3. **真正的 fork 分叉在 `origin/feat/pipeline-stages`（= 当前 HEAD）**：相对 `upstream/main` 为 100 ahead / 6 behind，125 个文件变化，其中 29 个文件是 fork 独有，1 个文件是 upstream 独有。
4. **变化重心在 `internal/application`**：`origin/main -> upstream/main` 中 `internal/application/service` 占 83 个文件、`internal/application/repository` 占 14 个文件；业务语义变化远大于目录结构变化。
5. **合并风险主要不是“结构冲突”，而是“同文件语义冲突”**：`wiki_ingest*`、`knowledge_process*`、模型 API、sandbox、迁移编号和 `docker-compose.yml` 都是高风险交叉区。

## 1. 提交关系（事实）

| 引用 | 提交 | 时间 | 说明 |
|---|---|---|---|
| `origin/main` | `a95039846` | 2026-12-16 20:22:47 +0800 | fork 的 main，旧快照 |
| `upstream/main` | `291ca9f57` | 2026-12-22 11:38:10 +0800 | 上游最新 main |
| `HEAD` | `f1baa93e5` | 2026-12-22 11:31:25 +0800 | 当前分支 `feat/pipeline-stages`，与 `origin/feat/pipeline-stages` 同步 |
| merge-base（HEAD 与 upstream/main） | `3b7f18c98` | 2026-12-19 08:58:24 +0800 | `fix: decode knowledge TXT previews as UTF-8 (#6078)` |

提交计数：

- `origin/main ... upstream/main`：`0 48`，即 origin/main 落后 48 个提交，且没有独有提交。
- `HEAD ... upstream/main`：`100 6`，即当前 fork 分支领先 100 个提交、落后 6 个提交。
- `HEAD ... origin/main`：`142 0`，即当前分支领先 origin/main 142 个提交。

`origin/main` 与 `upstream/main` 的共同历史说明：`origin/main` 只是 2026-12-16 的上游快照，fork 的自主工作没有合并进 `origin/main`。

## 2. `origin/main -> upstream/main` 的代码结构差异

### 2.1 总体规模（事实）

- 243 个文件变化：204 修改、39 新增、0 删除
- `+10,711 / -1,161`
- 仓库文件数：6,840（origin/main）→ 6,879（upstream/main），净增 39
- 顶层目录：无新增、无删除（`git ls-tree --name-only` 对比为空）

结论：**upstream 在这段时间内没有做包级/目录级重构，属于在既有模块内追加文件和修改实现。**

### 2.2 变化分布（事实）

按顶层目录统计的变化文件数：

| 目录 | 变化文件数 |
|---|---:|
| `internal` | 158 |
| `frontend` | 48 |
| `website-docs` | 8 |
| `migrations` | 8 |
| `docreader` | 5 |
| `client` | 4 |
| `miniprogram` | 2 |
| `mcp-server` | 2 |
| `cli` | 2 |
| `docs` | 2 |
| 根文件（`.env.example`、`docker-compose.yml`） | 2 |
| `tests` / `config` | 各 1 |

`internal` 内部的主要集中区：

| 子模块 | 变化文件数 |
|---|---:|
| `internal/application/service` | 83 |
| `internal/application/repository` | 14 |
| `internal/types` | 13 |
| `internal/models` | 12 |
| `internal/sandbox` | 11 |
| `internal/handler` | 8 |
| `internal/router` | 5 |
| `internal/migrations`（含 versioned/sqlite） | 8 |

### 2.3 新增文件的结构含义（事实 + 推断）

39 个新增文件集中在以下结构点：

**Wiki 入库可靠性**

- `internal/application/repository/wiki_ingest_map.go`
- `internal/application/repository/wiki_page_contributions.go`
- `internal/application/service/wiki_ingest_deadline.go`
- `internal/application/service/wiki_ingest_hub.go`
- `internal/application/service/wiki_ingest_limits.go`
- `internal/application/service/wiki_ingest_map_checkpoint.go`
- `migrations/versioned/000146_wiki_ingest_map_steps.*`
- `migrations/versioned/000147_wiki_page_contributions.*`
- `migrations/sqlite/000060_wiki_ingest_map_steps.*`
- `migrations/sqlite/000061_wiki_page_contributions.*`

推断：Wiki 入库从“单文件进度”进一步细化为“Map 步骤检查点 + 页面贡献记录 + 任务时限/预算限制”。新增持久化表说明这部分已有跨任务恢复需求，不再只是内存状态。

**知识处理与模型解析**

- `internal/application/service/embedding_model_helper.go`
- `internal/application/service/knowledge_json_fallback.go`
- `internal/router/knowledge_task_cleanup.go`
- `internal/infrastructure/web_search/duckduckgo_empty_test.go`
- `internal/models/vlm/remote_api_required_image_test.go`

推断：新增了跨租户 embedding 解析、JSON 模式不支持时的回退、按租户/尝试批量清理知识任务，以及 VLM 必须带图片的契约测试。

**前端**

- `frontend/src/views/knowledge/wiki/WikiSourceNotes.vue`

推断：Wiki 页面新增“来源注释”展示区，对应后端 `wiki_page_contributions`。

**文档与测试**

- 多个 `*_test.go` 新增文件，说明 upstream 这批变化以缺陷修复和契约加固为主，测试与实现同步增加。

### 2.4 主要修改区域（事实 + 推断）

高改动量文件（按增删行数）：

| 文件 | 变化 |
|---|---|
| `internal/application/service/knowledge_settings_test.go` | +371 |
| `frontend/src/views/settings/components/McpServiceDialog.test.ts` | +358 / -2 |
| `frontend/src/views/settings/components/McpServiceDialog.vue` | +275 / -14 |
| `internal/sandbox/e2b_remote_client_test.go` | +281 |
| `internal/application/service/tenant_sandbox_config_test.go` | +268 / -7 |
| `internal/application/service/wiki_ingest_deadline_test.go` | +250 |
| `client/knowledge.go` | +233 / -8 |
| `internal/application/service/knowledge_orphan_test.go` | +240 |
| `internal/application/service/wiki_ingest_hub_test.go` | +228 |
| `internal/sandbox/e2b_remote_client.go` | +211 / -1 |
| `internal/types/knowledge.go` | +167 / -44 |
| `frontend/src/views/knowledge/components/UploadConfirmDialog.vue` | +144 / -57 |
| `internal/application/service/wiki_ingest_batch.go` | +176 / -23 |
| `internal/sandbox/docker_idle_sweeper.go` | +121 / -62 |

可以归纳为五个语义主题：

1. **知识处理配置与重解析**：`internal/types/knowledge.go`、`internal/types/knowledge_process.go`、`internal/application/service/knowledge_process*.go`、`internal/application/service/knowledge_reparse_scope.go`
2. **Wiki 入库恢复/截止时间/来源贡献**：`wiki_ingest_deadline.go`、`wiki_ingest_hub.go`、`wiki_ingest_limits.go`、`wiki_ingest_map_checkpoint.go`、`wiki_ingest_progress.go`
3. **Sandbox 生命周期与 E2B/Docker 后端**：`internal/sandbox/e2b_remote_client.go`、`docker_idle_sweeper.go`、`docker_remote_client.go`、`tenant_config.go`
4. **模型协议/多模态**：`internal/models/api/*`、`internal/models/vlm/*`、`internal/modelgov/chat.go`
5. **MCP 与知识任务清理**：`internal/router/knowledge_task_cleanup.go`、`internal/router/task_inspector.go`、`internal/handler/mcp_service.go`、前端 `McpServiceDialog.vue`

## 3. `origin` 实际活跃分支 vs `upstream/main`

因为 `origin/main` 是旧快照，真正代表 fork 代码结构的是 `origin/feat/pipeline-stages`（当前 HEAD）。

### 3.1 总体规模（事实）

- `HEAD -> upstream/main`：125 个文件变化，95 修改、29 删除（fork 独有文件）、1 新增（upstream 独有文件）
- `+2,361 / -6,668`
- 提交关系：100 ahead / 6 behind

### 3.2 fork 独有文件（事实）

以下 29 个文件存在于 fork，但不存在于 `upstream/main`：

```text
AGENTS.md
README-FORK.md
docs/design/scanned-document-ocr-layered.md
docs/design/scanned-ebook-artifact.md
internal/application/repository/wiki_ingest_stage_checkpoint.go
internal/application/service/graph_rate_gate.go
internal/application/service/key_pool.go
internal/application/service/knowledge_ebook.go
internal/application/service/knowledge_ebook_test.go
internal/application/service/knowledge_graph_backfill.go
internal/application/service/model_pool.go
internal/application/service/model_pool_test.go
internal/application/service/wiki_ingest_stage_flush_test.go
internal/application/service/wiki_ingest_stage_persistence_test.go
internal/application/service/wiki_ingest_summary_hardening_test.go
internal/application/service/wiki_stage_checkpoint.go
internal/application/service/wiki_stage_checkpoint_test.go
internal/infrastructure/docparser/epub_writer.go
internal/infrastructure/docparser/epub_writer_test.go
internal/infrastructure/docparser/mineru_page_texts.go
internal/infrastructure/docparser/mineru_page_texts_test.go
migrations/sqlite/000062_wiki_stage_checkpoints.*
migrations/sqlite/000063_wiki_stage_checkpoints_dockey.*
migrations/versioned/000148_wiki_stage_checkpoints.*
migrations/versioned/000149_wiki_progress_tables.*
```

推断：fork 在 Wiki 阶段检查点、模型池、图抽取限流、电子书/EPUB 输出、MinerU 页面文本等方面有独立实现，这些是 upstream 当前没有的结构。

### 3.3 upstream 独有文件（事实）

```text
internal/infrastructure/web_search/duckduckgo_empty_test.go
```

### 3.4 合并时的结构性交叉点

- 迁移编号：upstream 新增 `000146/000147`；fork 新增 `000148/000149`（以及 sqlite `000060/000061` vs `000062/000063`）。编号本身不冲突，但迁移顺序和 schema 依赖需要核对。
- `internal/application/service/wiki_ingest*`：双方都在改同一批文件，且 fork 还新增了 `wiki_stage_checkpoint.go`，冲突概率最高。
- `internal/application/service/knowledge_process*.go` 与 `internal/types/knowledge*.go`：upstream 正在重构 process overrides 的读写语义，fork 若也改过这些文件，需要逐段合并。
- `internal/sandbox/*`：upstream 修改 E2B/Docker 生命周期，fork 若依赖本地 sandbox 配置，需要回归。
- `docker-compose.yml`：upstream 新增 `WEKNORA_SANDBOX_DOCKER_MAX_CONTAINERS`、`WEKNORA_WIKI_INGEST_TIMEOUT`、`WEKNORA_WIKI_HUB_MAX_BYTES`、`WEKNORA_WIKI_HUB_MAX_SOURCES` 等环境变量。按 WeKnora 本地约定，**不要直接改 tracked 的 docker-compose.yml**，应通过 `docker-compose.override.yml` 和 `.env` 处理。

## 4. 结构差异结论

### 事实

1. `origin/main` 与 `upstream/main` 顶层目录完全一致，无目录/包级重构。
2. `origin/main -> upstream/main` 是纯增量：39 新增、0 删除、204 修改。
3. 变化集中在 `internal/application/service`、`internal/application/repository`、`internal/types`、`internal/sandbox`、`internal/models` 和 `frontend`。
4. fork 的活跃分支相对 upstream 有 29 个独有文件，集中在 Wiki 阶段检查点、模型池、图抽取限流、EPUB/MinerU 和本地部署文档。

### 推断

1. upstream 这批变化的主线是“知识处理可靠性 + Wiki 入库恢复 + Sandbox 生命周期 + 模型协议兼容”，不是架构重写。
2. fork 的结构分叉主要在 Wiki 流水线和模型池/限流层，属于同一业务域内的实现差异，合并时以语义冲突为主。
3. `origin/main` 不能作为 fork 当前结构的代表；后续比较、合并和评审应使用 `HEAD`/`origin/feat/pipeline-stages` 对 `upstream/main`。

### 建议

1. 合并 upstream 前，先以 `HEAD...upstream/main` 做三方 diff，重点检查 `wiki_ingest*`、`knowledge_process*`、`internal/types/knowledge*`、`internal/sandbox/*`。
2. 合并后必须在 222 上构建并跑迁移，确认 `000146/000147` 与 fork 的 `000148/000149` 顺序和 schema 一致。
3. 不要直接改 tracked 的 `docker-compose.yml`；把 upstream 新增环境变量映射到本地 override 或 `app.env`。
4. 如果需要长期跟踪上游，建议定期把 `upstream/main` 合入 fork 的活跃分支，而不是只更新 `origin/main`。

### 未知项

- upstream 这 48 个提交中是否存在未在 diff 中体现的运行时行为变化（需要构建/测试或阅读具体实现）。
- fork 的 100 个提交是否与 upstream 的 6 个新提交存在语义冲突（当前只做文件级/结构级判断）。
- 本地部署实际使用的镜像/二进制是否已经包含 upstream 这批变化。

## 5. 分析限制

- 仅做 git diff 和文件结构分析，未执行 `go build`、`go test`、前端构建或 222 上的部署验证。
- 未逐文件审查所有 243 个变化文件，只对高改动量和新增结构点做了抽样阅读。
- 行数统计包含测试、文档、i18n 和截图，不能直接等同于业务代码规模。
