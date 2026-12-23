# Wiki 显示层重构方案（让多轮构建进度可见、状态一致）

- 任务：T-20261223-001
- 分支：`feat/pipeline-stages`
- 背景：阶段交还（`WEKNORA_WIKI_STAGE_HANDOFF=strict`）与段级降级/needs_remap 已上线，但三个展示面仍不一致，长文档多轮交付在 UI 上表现为“一直排队 / 0 页”。

## 0. 问题（222 实测证据）

| 展示面 | 数据来源 | 状态词表 | 进度 |
|---|---|---|---|
| KB 文档列表（`KnowledgeBase.vue`） | `knowledges.parse_status` + 前端时间启发式 | pending/processing/finalizing + “排队中/疑似卡住” | 无页数 |
| Wiki 恢复表（`WikiDocumentRecovery.vue` → `GET /knowledgebase/{kb}/wiki/documents`） | `wiki_recovery.go` 的 CASE + 实时子查询 | pending/running/completed/partial/failed/skipped/not_started | 有 N/M（仅 running/pending 实时） |
| 系统文档进度（`DocumentProgress.vue` → `/system/admin/runtime/documents`） | `document_progress.go` | queued/retrying/processing/failed | 完全无页数 |

根因：
1. **状态词表不统一**：queued/pending/processing/running/finalizing 三套混用；阶段交还的 5s 间隙被 UI 抓成 pending，看起来“回到队列”。
2. **进度计数归零**：重新领取会重写 `wiki_ingest_results` 行，`pages_done/total` 变 0（多轮交付下 UI 永远显示 0/0）。
3. **无阶段维度**：用户无法区分 Map（可 50 分钟）/Taxonomy/Reduce；前端用固定分钟数猜“排队/卡住”，把正常长 Reduce 误报。
4. **agent 路径不发 references 事件**（检索结果抽屉无数据）；fallback 答案被剥引用（独立问题，另案）。

## 1. 目标与不变式

- **单一状态机**：所有展示面共用 `stage`：
  `queued | mapping | taxonomy | reducing | publishing | completed | failed | skipped`
  （failed = 终态失败等用户 `/wiki/retry`；skipped = 无 chunks/文本不足/文档删除）
- **进度单调**：`pages_applied / pages_total` 在一次 source_attempt 内只增不减，跨交付、跨 handoff 累计；仅新解析代次重置。
- **“排队”有定义**：只有“op 存在且未被领取、且 next_run_at 在未来”才 queued；已领取一律 stage。
- **卡住在服务端算**：按阶段预算 + stage_started_at 判定 stalled，前端不再用固定分钟数。

## 2. 数据模型（迁移 000150，幂等）

`wiki_ingest_results` 新增可空列（旧库 `ADD COLUMN IF NOT EXISTS`）：

- `stage VARCHAR(16)`、`stage_started_at TIMESTAMPTZ`
- `pages_applied INT NOT NULL DEFAULT 0`（单调）
- `pages_total INT NOT NULL DEFAULT 0`
- `attempt_epoch INT`、`next_run_at TIMESTAMPTZ NULL`

旧 `pages_done/pages_total` 保留为终态快照与兼容字段。

## 3. 写入点（全部挂进已有事务）

| 时机 | 字段 |
|---|---|
| `ReserveWikiAttempt`（领取） | `stage='mapping'`（首次）/`stage='reducing'`（needs_remap/resume）、`attempt_epoch+1`、`next_run_at=NULL` |
| `ProcessWikiIngest` Map 结束 | `stage='taxonomy'` |
| `planBatchTaxonomy` complete | `stage='reducing'` |
| Reduce 写页事务（`ReserveWikiPage` 同事务） | `pages_applied = pages_applied + 1`（与 Applied/EffectsDone 一致） |
| `handoffStage`（阶段交还） | `stage='queued'`、`next_run_at=now+followUpDelay` |
| finalize/发布 | `stage='publishing'` |
| `saveWikiOutcome`（终态） | `pages_applied=done`、`pages_total`、`stage=completed/failed/skipped`；**op 删除后显示仍有快照** |

降级（`degraded/degradation`）与 `needs_remap` 已在冻结计划里；显示层把它们映射到 failed/completed+提示文案。

## 4. API（向后兼容，只加字段）

- `WikiDocument`（`/wiki/documents`）增加：`stage`、`stage_started_at`、`pages_applied`、`next_run_at`、`stalled`、`degraded`、`degradation`；`wiki_status` 由 stage + op 状态派生（queued 只在确实未领取时出现）；`pages_done/total` 兼容取值。
- `DocumentProgress`（系统页）同字段；删掉 queued/retrying 独立映射。
- （另案）agent 路径发 `EventAgentReferences`、`emitFallbackAnswer` 用请求级 registry 保留引用。

## 5. 前端

- 阶段标签：mapping=提取中 / taxonomy=目录规划 / reducing=写入页面 / publishing=发布中 / queued=等待下一次构建（带 next_run_at 文案）。
- 所有列表显示“已完成 N/M 页”（单调计数），handoff 间隙也显示 N 而不是 0。
- “排队中/疑似卡住”改为读服务端 `stalled/next_run_at`；degraded 显示“完成（有降级：pass0 1/12 段失败）+ 补抽入口”。
- i18n 补 zh-CN/en-US 文案；`wikiStatusRefresh` 单测更新。

## 6. 测试

- 后端：跨两次 handoff 后 `pages_applied` 单调、stage 顺序正确；op 删除后 `wiki/documents` 用快照；degraded 文档 retry → needs_remap → 只补失败段。
- 前端：新词表单测；快照契约测试。
- 回归：chat pipeline 引用、web 引用、历史轮脱敏不受影响。

## 7. 分期与回滚

| 阶段 | 内容 | 效果 |
|---|---|---|
| P0 | 迁移 150 + 写入点 + API 加字段（不动前端） | 数据就位，旧 UI 不受影响 |
| P1 | 前端统一词表与单调页数 | 长任务进度可见 |
| P2 | stalled 服务端判定 + degraded 展示 + 观测指标（ref/带页码引用占比） | 卡住/降级可度量 |

回滚：迁移列可空，删字段即回退；前端按字段缺失降级到旧词表。

## 8. 与已上线机制的关系

- 阶段交还/预算（`WEKNORA_WIKI_*_TIMEOUT`、`STAGE_HANDOFF`）：stage 字段直接记录它们的结果；
- 终态 failed 显示（已上线）：failed 语义与本方案一致；
- needs_remap/降级（已上线）：degraded → 前端“补抽失败段”入口；
- 页预算耗尽连坐（已改 failed）：显示层无需再动。
