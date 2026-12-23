# Wiki 入库可靠性代码分阶段重构方案（修订版）

- 任务：T-20261223-001
- 当前分支：`feat/pipeline-stages`
- 当前 HEAD：`905832d95`（2026-12-23 12:13:20 +0800，`test(wiki): cover pass0 degradation recording and the needs_remap gate`）
- 相对 `upstream/main`：已合入（merge-base `291ca9f57`）；fork 独有改动集中在 wiki 可靠性链路
- 工作区：除未跟踪的 `docs/analysis/document-ingestion-pipeline-analysis.md` 外干净
- 方案性质：只读分析完成；本方案只规划重构，未改代码、未构建、未执行测试
- 最后复核时间：2026-12-23（若分支继续前进，先按第 0 节重新取基线）

---

## 0. 基线事实

### 0.1 规模与上游对比

| 文件 | upstream/main | HEAD | fork 增量 |
|---|---:|---:|---:|
| `internal/application/service/wiki_ingest.go` | 3975 | 4090 | +115 |
| `internal/application/service/wiki_ingest_batch.go` | 3003 | 3191 | +188 |
| `internal/application/service/wiki_ingest_progress.go` | 646 | 947 | +301 |
| `internal/application/service/wiki_ingest_deadline.go` | 61 | 147 | +86 |
| `internal/application/service/wiki_ingest_taxonomy.go` | 333 | 483 | +150 |
| `internal/application/service/wiki_stage_checkpoint.go` | 0 | 189 | +189（新文件） |

- `ProcessWikiIngest`：上游 `264-1357` = 1093 行；HEAD `269-1516` = **1247 行**（上游占约 88%）。
- `progress != nil`：上游 29 处，HEAD **39 处**（fork 新增 10 处）。
- 阶段配置读取点（wiki*.go 非测试范围）：`wikiStageHandoffEnabled` 5 处、`WikiStageTimeout` 5 处；环境变量集中在 `wiki_ingest_deadline.go:14-99`，fork 新增 6 个：
  - `WEKNORA_WIKI_MAP_TIMEOUT`
  - `WEKNORA_WIKI_TAXONOMY_TIMEOUT`
  - `WEKNORA_WIKI_REDUCE_TIMEOUT`
  - `WEKNORA_WIKI_STAGE_HANDOFF`
  - `WEKNORA_WIKI_TAXONOMY_PARALLEL`
  - `WEKNORA_WIKI_MAP_DEGRADE_FAIL_RATIO`（`beac9229d` 新增）
- 上游仅有 `WEKNORA_WIKI_INGEST_TIMEOUT`（`wiki_ingest_deadline.go:14-20`），无 handoff/阶段预算概念。
- 上游 `wiki_ingest.go` 已包含 5 个 taxonomy 常量（`PromptMaxPaths`、`FolderPoolMax`、`FeedAllMaxFolders`、`RelevantTopK`、`PlanChunkSize`）；fork 在同一位置追加 3 个（`PhaseMax`、`ChunkTimeout`、`SlotAttemptTimeout`）。
- `taxonomyCheckpoint`（`wiki_ingest_progress.go:275`）以单个文档身份作为批级规划的缓存锚点。
- 检查点保留 7 天：`internal/container/recover_pending_wiki_tasks.go:25-27,78`。

### 0.2 测试与耦合

- 71 个 wiki 测试文件，约 17217 行。
- 内部结构耦合（`WikiBatchContext{` / `stageCheckpoints` / `progress != nil` / `wikiIngestService{`）共 **142 处**、36 个文件：
  - fork 新增测试：18 处
  - fork 修改过的上游测试：20 处
  - 上游未改动测试：104 处（约 74%）
- fork 新增测试文件：`wiki_ingest_stage_flush_test.go`、`wiki_ingest_stage_handoff_test.go`、`wiki_ingest_stage_persistence_test.go`、`wiki_ingest_summary_hardening_test.go`、`wiki_ingest_taxonomy_parallel_test.go`、`wiki_stage_checkpoint_test.go`、`wiki_ingest_pass0_degradation_test.go`。

### 0.3 最新提交带来的变化（相对初版分析）

`beac9229d` + `905832d95`：

- `WikiBatchContext` 新增 `Pass0FailedSegments` / `Pass0TotalSegments` / `pass0Degradation sync.Map`（`wiki_ingest.go:1651-1661`）。
- `wikiProgressBatch.restored()` 增加 `NeedsRemap` 分支；`persistMapStates` 增加 `degradedByKID` 参数；`resumeWikiCheckpoint` 写回 `needs_remap` / `taxonomy_done=false`（`repository/wiki_ingest_budget.go`）。
- 新环境变量 `WEKNORA_WIKI_MAP_DEGRADE_FAIL_RATIO`（`wiki_ingest_deadline.go:68`）。
- 新测试 `wiki_ingest_pass0_degradation_test.go`（77 行）。
- 工作区此前的 9 个未提交改动已随该提交入库，工作区已干净。

---

## 1. 根因摘要与已解决未知项

### 1.1 根因

1. **上游单体底座**：`ProcessWikiIngest` 上游已 1093 行、双轨上游 29 处、`wiki_ingest.go` 上游 3975 行。fork 是在其上加层，不是从零堆出来的。
2. **上游 12 月连续增量**：`wiki_ingest_progress.go` 演化 `12-03 → 12-05 ×2 → 12-11 → 12-16`；PR #6597（整合 #6347/#3443/#5858/#6477/#4817，保留各自提交历史）、PR #7038（Fixes 7 个 issue，沿用已有逐页回执）均明确选择增量修补。
3. **fork 5 天 47 个 wiki commit**（12-19~12-23），全部是线上失败模式的修补，无结构整理。
4. **双轨是接口兼容设计**：`WikiIngestProgressRepository` 是“持久队列的可选扩展”（`internal/types/interfaces/wiki_ingest_progress.go:11`）；Lite/旧路径/单测 `progress == nil`。
5. **配置逐点读取**：每个机制是独立开关，便于灰度/回滚；沿用上游 `os.Getenv` 包级风格。
6. **taxonomy 键在文档级**：检查点表按 `(pending_op_id, stage, 输入哈希)` 建，批级规划没有批级锚点，只能借用文档身份。
7. **没有重构窗口与验证成本**：12-20 rehearsal 14 个冲突文件、12-22 正式合并；开发机不能构建/测试；测试大量引用内部字段。

### 1.2 已解决的未知项

- **上游 4 轮补丁有 PR 讨论**：`dc74b04fe`/`032060bcd`/`f32e53b3b` 属 PR #6597（2026-12-05 合并，100 文件 +17078/−264）；`7936139e2` 属 PR #7038（2026-12-17 合并，Fixes #3462/#1795/#6116/#5830/#4751/#4016/#2718）。
- **fork 新增 10 处 `progress != nil`**：2 处在 `handoffStage` 内（受 `WEKNORA_WIKI_STAGE_HANDOFF` 控制），8 处是常开持久路径（仅 `progress == nil` 跳过）；10 处均可收进 no-op 实现。
- **12-20 rehearsal 冲突分布**：`git merge-tree` 复现 14 个冲突文件 / 22 个冲突块；`ProcessWikiIngest` 函数体内 **0 块**。冲突热点在周边小函数：
  - `wiki_ingest.go`：`enqueueWikiIngestTrigger`、`enqueueWikiRetract`、`scheduleCappedRetry`、`scheduleStaleClaimRecheck`、`generateWithTemplateResult`
  - `wiki_ingest_cite.go`：`parseSegmentedExtraction`、`splitChunksIntoCitationBatches`、`classifyChunkCitations`
  - `wiki_ingest_longdoc.go`：`generateDocumentSummary`
  - `wiki_ingest_batch.go`：`scheduleFollowUp`（仅 `WikiIngestTimeout()` → `wikiIngestTaskTimeout` 一行）
  - `wiki_ingest_followup.go`：`scheduleFollowUpRecheck`
  - `container/recover_pending_wiki_tasks.go`：`recoverPendingWikiTasks`
- **测试耦合归属**：142 处中 fork 新增测试 18、fork 改过的上游测试 20、上游未改动测试 104。

---

## 2. 目标与原则

### 目标

1. 降低 fork 增量带来的结构复杂度与双轨分支数量。
2. 降低未来与上游合并时的冲突面。
3. 保持行为不变：默认配置（handoff 关闭）与 upstream 一致；handoff 开启时与当前分支一致。
4. 检查点保持“纯缓存”语义：删除全部检查点行后行为退化为无缓存，不影响正确性。

### 原则

- 不重写上游结构，只隔离/收敛 fork 增量。
- 测试优先：每阶段独立 commit，跑同一套回归测试。
- 只做增量式结构变更：不改名、不移动 `WikiBatchContext` 现有字段、不改上游测试文件。
- 不改 schema、不加依赖、不动 `docker-compose.yml`、不在开发机构建。

### 相对初版方案的修订

1. 不整体拆分 `wiki_ingest.go`（上游 3975 行不移动），只迁 fork 新增内容。
2. `ProcessWikiIngest` 拆分定位为降低认知负担，不是消除合并冲突；新增独立的“冲突面收敛”阶段。
3. 双轨收敛分两步：先 fork 新增 10 处，再决定是否做上游 29 处。
4. 测试改动预期：大头在上游测试（104/142），优先 additive 变更。

---

## 3. 分阶段计划

### 阶段 0 — 基线固化

- 从 `905832d95` 建重构分支（如 `refactor/wiki-reliability`）。
- 在 222 执行基线：
  - `export PATH=/usr/local/go/bin:$PATH`
  - `CGO_ENABLED=1 go build ./...`
  - `go vet ./...`
  - `go test ./internal/application/service -run Wiki`
  - `go test ./internal/application/repository`
- 记录行为契约：
  - 默认关闭 handoff 时的阶段调用序列
  - handoff 开启时的阶段切换点
  - 检查点键格式 `(pending_op_id, stage, 输入哈希)`
- 补读未通读文件（见第 7 节）。

验证：基线全绿并留档。风险：无代码改动。

### 阶段 1 — 阶段策略对象化（6 个 env 收敛）

- 新建 fork 自有文件 `wiki_stage_policy.go`：`WikiStagePolicy` 持有 map/taxonomy/reduce 超时、`handoffEnabled`、`taxonomyParallel`、`degradeFailRatio`、`tailReserve`。
- `NewWikiStagePolicyFromEnv()` 在服务构造时读取一次；替换：
  - `wikiStageHandoffEnabled()`（5 处）
  - `WikiStageTimeout()`（5 处）
  - `wikiMapDegradeFailRatio()`
  - `wikiTaxonomyParallel()`
- **保留上游 `WikiIngestTimeout()` 原函数不动**（被 `scheduleFollowUp` 等上游高频冲突函数调用）。
- 新增 env 快照测试：构造一次后修改环境变量不影响已注入策略。

证据：`wiki_ingest_deadline.go:14-99`；`wiki_ingest_batch.go:660/671/934/963/998`。
验证：`wiki_ingest_deadline_test.go`、`wiki_ingest_stage_handoff_test.go` 不改通过；新增策略测试。
风险：低。`wikiIngestService{}` 字面量测试需补默认值——实现前先统计 `wikiIngestService{` 用法。

### 阶段 2 — 冲突面收敛

把 fork 在**上游高频修改函数**中的插入下沉到 fork-owned 函数/一行 hook，减少未来合并冲突：

| 文件 | 函数 |
|---|---|
| `wiki_ingest.go` | `enqueueWikiIngestTrigger`、`enqueueWikiRetract`、`scheduleCappedRetry`、`scheduleStaleClaimRecheck`、`generateWithTemplateResult` |
| `wiki_ingest_cite.go` | `parseSegmentedExtraction`、`splitChunksIntoCitationBatches`、`classifyChunkCitations` |
| `wiki_ingest_longdoc.go` | `generateDocumentSummary` |
| `wiki_ingest_batch.go` | `scheduleFollowUp` |
| `wiki_ingest_followup.go` | `scheduleFollowUpRecheck` |
| `container/recover_pending_wiki_tasks.go` | `recoverPendingWikiTasks` |

- 做法：fork 逻辑（4h 超时、并行参数、超时预算、检查点清理等）下沉到 `wiki_ingest_*_fork.go` 新文件，上游函数内只留单行调用。
- **不移动上游函数本体**（移动会让上游补丁无法应用）。

验证：调用序列契约测试；`git diff` 中上游函数只出现单行变更。
风险：中。收益：直接降低下次合并冲突数（本次 14 文件 / 22 块）。

### 阶段 3 — 双轨收敛

#### 3a. fork 新增的 10 处（先做）

- 引入 `wikiProgressRecorder` 接口 + `noopProgressRecorder`，替换 `wiki_ingest_batch.go` 第 `660, 671, 881, 900, 926, 960, 970, 976, 980, 987` 行。
- noop 语义必须与 nil 完全等价：
  - `restored() = false`、`taxonomyDoneEverywhere() = false`、`lockDeferred = false`
  - `taxonomyUpdates()` 原样返回输入；`meter() = ctx`；`taxonomyCheckpoint() = nil`
  - `persistMapStates` / `persistPlannedTaxonomy` / `stage` 赋值 → no-op
  - `handoffStage` 内 660/671 需保留分支或返回错误，逐点核对
- 覆盖 `beac9229d` 新增的 `degradedByKID` 参数（`persistMapStates`）。

#### 3b. 上游 29 处（单独提交，可选）

- 仅在 3a 验证通过后做；涉及 `wiki_ingest_progress.go` / `wiki_ingest_batch.go`，上游仍高频修改（12-16/17/18 均有提交），未来合并会产生冲突。
- 若不接受冲突成本，可只做 3a，并约定“新增代码必须走 recorder”。

验证：逐点确认原 `if` 条件无副作用（960/970 有 `&&` 短路）；全量 wiki 测试；删除检查点表后重跑一致。
风险：3a 低、3b 中。回滚：两个独立 commit。

### 阶段 4 — taxonomy 检查点键稳定化（fork 自有表）

- 当前 `taxonomyCheckpoint`（`wiki_ingest_progress.go:275`）用“优先中文档，否则最小领取 id”做批级规划锚点。
- 改为稳定 `batchKey`：对 `pendingOps` 的 `dbID` 排序后取集合哈希（或使用覆盖整批输入的 input hash）。
- 兼容策略：旧键读不到就重算（纯缓存原则），无需 SQL 迁移。
- 与 `NeedsRemap` / `TaxonomyDone` 语义一起验证：remap 后 `TaxonomyDone=false` 触发重新规划，缓存键变化不应导致错误跳过。

验证：同批不同领取顺序命中同一缓存；删除检查点行后行为一致。
风险：中（涉及规划结果复用）。回滚：单 commit。

### 阶段 5 — 拆分 `ProcessWikiIngest`（按 fork 增量块切）

顺序：

1. `handoffStage` 闭包（`wiki_ingest_batch.go:657`）→ `wikiProgressBatch` 方法；
2. taxonomy 段（`960-1000` 附近）→ `runTaxonomyStage(...)`；
3. settle/finalize 尾段（`1002` 之后）→ `runSettleStage(...)`；
4. Map 段与 Reduce 段（含上游逻辑）→ 最后做，且只抽 fork 增量块，上游行保持原位。

- 引入显式 `batchState` 承接闭包共享变量；字段只增不改名。
- 每切一段跑一次全量 wiki 测试 + 行为契约对比。

证据：`wiki_ingest_batch.go:657`、`934-935`、`998-999`、`1041`。
风险：高（闭包变量多，1247 行）。缓解：3.1 单独做，再逐段；每段单独 commit。
注意：上游仍在改 `wiki_ingest_batch.go`，此阶段会产生一次性合并冲突，建议在上游短时无大改时做。

### 阶段 6 — 只迁移 fork 新增内容，不整体拆 `wiki_ingest.go`

- 迁移 3 个 fork 新增 taxonomy 超时常量（`wiki_ingest.go:2285-2299`）到 `wiki_ingest_taxonomy.go`。
- degrade 相关字段/方法可留在 `WikiBatchContext` 或迁入 `wiki_ingest_degradation.go`。
- 上游 3975 行不移动（上游 70 次提交、12-17/12-18 仍活跃）。
- 纯移动拆分如确有必要，另开后续任务，不与本次重构混在一起。

### 阶段 7 — 清理与收尾

- 合并 `followUpDelay := wikiFollowUpDelay` 重复定义（`wiki_ingest_batch.go:670` 与 `1508`），确认 1508 处上下文是否可合并。
- 决定 `progress.stage`（仅 2 处赋值：`950`、`1031`）：补全状态机或删除。
- 更新 `.env.example` / 文档：补齐 6 个 env（当前仅 `WEKNORA_WIKI_INGEST_TIMEOUT`）。
- 复核新增测试 `wiki_ingest_pass0_degradation_test.go` 的耦合方式。

---

## 4. 验证门禁与回滚

- 每阶段门禁（均在 222 执行）：
  1. `CGO_ENABLED=1 go build ./...`
  2. `go vet ./...`
  3. `go test ./internal/application/service -run Wiki`
  4. `go test ./internal/application/repository`
- 行为等价验证：
  - 默认配置下断言阶段调用序列与 upstream 一致；
  - 删除 `wiki_ingest_stage_checkpoints` 全部行后重跑结果一致；
  - `needs_remap` 路径单独测试（可扩展 `wiki_ingest_pass0_degradation_test.go`）。
- 回滚：每阶段单独 commit；本方案不改 schema，回滚无数据副作用。

---

## 5. 风险矩阵

| 风险 | 阶段 | 缓解 |
|---|---|---|
| 闭包变量多，切分改变求值/执行时机 | 5 | 先引入 `batchState` 机械替换；逐段测试 |
| 包装导致 `if` 内参数被提前求值 | 3 | 逐点核对原条件是否有副作用；960/970 依赖 `&&` 短路 |
| 修改上游活跃文件增加合并冲突 | 1/2/3b/5 | 2 阶段把 fork 插入下沉到单行 hook；3b 可跳过；5 选窗口期 |
| taxonomy 键变更使已有检查点失效一次 | 4 | 可接受（纯缓存），发布说明标注 |
| 上游测试耦合 104 处 | 全程 | 只做 additive 变更，不改名/不移动现有字段 |
| 上游继续前进导致基线过期 | 全程 | 每阶段开始前重跑第 0 节基线 |

---

## 6. 阶段优先级建议

1（策略对象）→ 2（冲突面收敛）→ 3a（fork 双轨）→ 4（taxonomy 键）→ 5（拆函数）→ 3b（上游双轨，可选）→ 6/7（清理）。

理由：1/2 低风险且直接降低后续合并成本；5 收益大但风险最高、且不是冲突热点，放后；3b 涉及上游活跃代码，最后决定是否做。

---

## 7. 未读文件与限制

以下文件未逐行通读，实现前需补读：

- `wiki_ingest_longdoc.go`（仅看 diff 片段）
- `wiki_ingest_cite.go`、`wiki_ingest_taxonomy.go`、`wiki_ingest_dedup.go`
- `wiki_ingest_progress.go`（部分）
- `wiki_ingest_settlement.go`、`wiki_ingest_followup.go`、`wiki_ingest_publication.go`、`wiki_ingest_hub.go`、`wiki_ingest_page_retry.go`、`wiki_ingest_limits.go`
- `wiki_page.go` 及 repository 层文件
- `docs/analysis/document-ingestion-pipeline-analysis.md`（未跟踪，579 行）

限制：本方案未执行构建或测试；所有结论基于静态读取与 git 分析。

---

## 8. 待确认

1. 是否接受 3b（收敛上游 29 处双轨）带来的未来合并冲突成本？
2. 是否接受阶段 4 让已有 taxonomy 检查点一次性失效？
3. 阶段 5 是否等上游进入低改动窗口再做？
4. 重构分支命名与提交粒度是否有团队约定？

---

## 9. 实施记录（2026-12-23）

### 9.1 分支与提交

分支 `refactor/wiki-reliability`，基于 `40bb1463d`，已推送 `origin`（fork）供 222 验证。
每阶段一个 commit：

| # | commit | 内容 |
|---|---|---|
| 1 | `2f949ee76` | 阶段 1：`WikiStagePolicy` 环境快照 |
| 3a | `b4cf34d2e` | 阶段 3a：fork 双轨收敛为 nil 安全 helper |
| 2 | `d95ac0331` | 阶段 2：冲突面收敛 |
| 4 | `02c6a464d` | 阶段 4：taxonomy 锚点稳定化 |
| 5 | `40a2eea7a` | 阶段 5.1/5.2：抽出 handoff 与 taxonomy 阶段 |
| 6 | `8d02abd06` | 阶段 6：taxonomy 超时常量迁移 |
| 7 | `77f412047` | 阶段 7：follow-up 节奏复用 + `.env.example` |

### 9.2 各阶段结果

- **阶段 1**：新增 `wiki_stage_policy.go`。`NewWikiIngestService` 构造时 `NewWikiStagePolicyFromEnv()` 读一次 env；`nil` 策略（结构体字面量测试）逐次读 env，保持旧行为。替换 batch.go 的 5 处阶段超时/handoff、degrade 比例与 taxonomy 并行度。上游 `WikiIngestTimeout()` 未动。新增 `wiki_stage_policy_test.go`（快照 + nil 回退）。
- **阶段 3a**：新增 `wiki_progress_driver.go`，把 8 个常开分支收进 `mapRoundStatus` / `taxonomyWork` / `taxonomyDivisor` / `deferredLock` / `restored` / `releaseForHandoff` / `persistMapStates` 等 nil 安全 helper；`wiki_ingest_batch.go` 的 `progress != nil` 39→27（服务内 39→37）。新增 nil 语义测试。
- **阶段 2**：`recoverPendingWikiTasks` 的 12 行检查点清理下沉为 `container/wiki_stage_checkpoint_prune.go` 的一行调用；硬编码 `4 * time.Hour` 改为 `service.WikiIngestTaskTimeout`；`generateWithTemplateResult` 的 3 行调用超时包装下沉为 `wiki_ingest_call.go` 的 `wikiChatAttempt`。
  - `wiki_ingest_cite.go` / `wiki_ingest_longdoc.go` 的 fork 改动是**整函数重写**（签名与主体都变），无法用“单行 hook”收敛；强行下沉会把上游代码搬进 fork 文件，反而增大冲突，故未做。
- **阶段 4**：`taxonomyCheckpoint` 锚点改为“`knowledge_id` 字典序最小的入库领取”，不再依赖触发文档或领取 id 顺序；同批成员变化时锚点变化并自然重算（纯缓存）。新增 `wiki_ingest_taxonomy_anchor_test.go`。
- **阶段 5**：5.1 `handoffStage` 闭包 → `(*wikiIngestService).handoffStage`；5.2 taxonomy 段 → `runTaxonomyStage`。`ProcessWikiIngest` 1247 → 1154 行（−93）。
  - 5.3/5.4 暂缓：尾段与 Map/Reduce 段以**上游代码为主**，且被大量闭包变量共享；迁移属于“搬上游代码”，与阶段 2 的目标相反，且 rehearsal 显示该函数体内冲突块为 0。
- **阶段 6**：3 个 fork taxonomy 超时常量迁入 `wiki_ingest_taxonomy.go`；`WikiBatchContext` 字段未动（避免上游测试 104 处耦合失效）。
- **阶段 7**：follow-up 节奏由 `resolveFollowUpDelay` 统一（handoff 与批尾共用）；`.env.example` 补齐 6 个 env；复核 `wiki_ingest_pass0_degradation_test.go` 只依赖 fork 自有 helper，可接受。
  - `progress.stage` **保留**：它在 `wiki_ingest_budget.go` 的“重试上限”失败原因字符串中被读取，删除会改变用户可见文案。

### 9.3 验证（均在 222 worktree `/root/weknora-refactor-wt`）

- `CGO_ENABLED=1 go build ./...`：通过。
- `go vet ./internal/application/service ./internal/container ./internal/application/repository`：通过。
- `go test ./internal/application/repository`：通过；`go test ./internal/container`：通过。
- `go test ./internal/application/service -run TestWiki`：失败集合与基线 `40bb1463d` **逐条一致**（仅耗时不同），可判定本次重构对测试观测行为等价。
- `gofmt -l`：5 个未格式化文件在基线与 HEAD 完全相同（既有问题，未触碰）。

### 9.4 基线遗留失败（与本重构无关，`40bb1463d` 同样失败）

| 测试 | 现象 | 归因（推断） |
|---|---|---|
| `TestWikiIngestCostBounds/long` | 期望 5 次模型调用，实际 4 | fork 的引用候选过滤/去重缓存少一次调用，测试期望未更新 |
| `TestWikiModelWindowSplitsCitations` | 提示词缺“尾部标记” | 候选按 name/alias 过滤，测试的 candidate 只有 Slug 无 Name，调用被整体跳过 |
| `TestWikiMissingModelCanBeRecovered` | `no such table: wiki_ingest_stage_checkpoints` | 测试 helper `newWikiPageRetryBatch` 未 AutoMigrate 新表（生产迁移存在） |
| `TestWikiIngestTimeoutAndClaimRecovery` | 期望 150m，实际 4h | 任务超时改为固定 4h 后测试未更新；同时暴露 9.5(3) |
| `TestWikiMapDeadlineIsolatesSiblingsAndResumesSegments/exhausted` | 慢文档始终 `running`，不 `failed` | fork 的段级续跑/重试预算改变了终止时机 |

### 9.5 复核中发现、未擅自修改的问题

1. **`generateWithTemplateResult` 传参回归**：rehearsal merge 后 `callOpts` 只被计算和修改，实际传模型的是 `opts`；续写的 `callOpts.MaxTokens` 与 `responseFormatUnsupported` 的 `Format` 降级因此失效。上游 `291ca9f57` 传 `&callOpts`。本次只用 `wikiChatAttempt` 包装，未改变传参。
2. **`scheduleStaleClaimRecheck` 丢失上游 task-id 守卫**：`24cef396b`（rehearsal 恢复）删除了 `asynq.GetTaskID` 的 `wiki-ingest-next-recheck-` 分支，并把 `wikiClaimLifetime()` 改为 `wikiClaimStaleAfter`；上游 `291ca9f57` 仍有该守卫。
3. **领取寿命小于任务寿命**：`wikiClaimLifetime()` = `max(90m, WikiIngestTimeout()+30m)`，默认 90m；`wikiIngestTaskTimeout` 固定 4h。运行超过 90m 的任务，其领取行可被其他 worker 重新领取（持久路径靠 epoch 拒绝旧 worker 写入，不会脏写，但会重复消耗模型与时间）。上游测试 `TestWikiIngestTimeoutAndClaimRecovery` 正是在断言“寿命必须覆盖任务超时”。

建议：以上三条各自独立 commit 修复，修复前先确认是否属于有意的 fork 取舍。

### 9.6 未做与后续

- 3b（上游 29 处 `progress != nil`）：未做，按方案留待确认。
- 5.3/5.4（settle 尾段、Map/Reduce 段）：未做，理由见 9.2。
- `website-docs/03-features/14-wiki.md` 的阶段 env 说明未补（文件存在既有编码损坏，改动风险高）。
