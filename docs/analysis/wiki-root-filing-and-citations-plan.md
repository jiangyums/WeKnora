# Wiki 根目录归位 + 逐句出处重构方案

- 日期：2026-12-24
- 分支：`refactor/wiki-reliability`
- 范围：解决「wiki 根目录残留 1004 个页面」与「wiki 知识没有逐句出处/原文链接」两个问题，另含 13 个泄漏模型思考过程的坏页、4 个畸形 slug 的数据修复。
- 不改：正文全量重生成（除专项修复）；不改用户手工编辑过的页面内容与归档位置。

## 0. 现状证据（2026-12-24，222 实测）

### 0.1 根目录页面

| 事实 | 证据 |
|---|---|
| KB `30aca34a` 共 4333 页（entity 3344 / concept 980 / summary 8 / index 1） | DB 查询 |
| `folder_id=''` 且 `category_path=[]` 的页面 **1004**（占 23%） | DB 查询 |
| 其中 **994 页来自《西部女人事情》(`17fffa37`)**；其他 7 篇每篇只有 1–2 个根页（即 summary/index） | DB 查询 |
| 根页创建日：12-21 683 个、12-22 66 个（其余为后续重跑更新） | DB 查询 |
| plan 对每个 slug 允许空路径（未分类），解析不校验覆盖 | `internal/application/service/wiki_ingest_taxonomy.go:52, 483-505` |
| 空路径不建文件夹；Reduce 只在 plan 有映射时赋 `FolderID` | `wiki_ingest_taxonomy.go:286-316`、`wiki_ingest_batch.go:3075-3079` |
| 全 chunk planned 即写 `TaxonomyDone=true`；之后重试 `skipTaxonomy` 直接跳过规划 | `wiki_ingest_progress.go:640-678`、`wiki_ingest_batch.go:960`、`wiki_ingest_progress.go:578-596` |
| frozen tree + 缓存校验在 12-22 19:03 才上线 | commit `5887e7148` |

### 0.2 出处与链接

| 事实 | 证据 |
|---|---|
| `source_refs`（文档级）覆盖 4332/4333 页；`chunk_refs` 覆盖 3376 页；`out_links` 4060 页；正文含 `[[slug|title]]` 的页面 4060 页 | DB 查询 |
| 页面正文 0 处 markdown 来源链接；仅 56 页以自然语言出现「第N页」字样（非结构化） | DB 查询 |
| UI 只在页脚列文档级「来源」，点击打开文档详情卡片（无页锚点） | `WikiBrowser.vue:257-265`、`KnowledgeBase.vue:1747-1750` |
| `WikiSourceNotes.vue` 依赖 `contributions`，但 `wiki_page_contributions` 全库仅 3 行——只有 hub 页（≥64KB 或 ≥32 来源）写分节 | `WikiSourceNotes.vue:1-8`、`wiki_ingest_hub.go:25-41` |
| 生成侧提示词**明确禁止**输出 chunk 句柄，正文不含任何可点出处 | `internal/agent/prompts_wiki.go:403-404` |
| 出处方案已设计（P0/P1/P2）但未实施 | `docs/analysis/wiki-page-citations-plan.md` |

### 0.3 附带发现

- **13 个页面正文泄漏模型思考过程**（以 `Let me analyze this task carefully...` 开头）：`entity/wang-zhen`（47302 字符）、`entity/peng-de-huai`、`concept/si-yang-guan-li`、`entity/kangbanyin`、`concept/zhang-huizhong-yundong`、`entity/xinjiang-junqu-houqin-yunshubu`、`entity/mogu-lake-reservoir`、`entity/alideng-nainai`、`entity/guan-tu-liang-nong-ju`、`concept/anlao-qouchou`、`entity/dongbei-guoying-nongchang`、`concept/jianguo-liye-lijia`、`summary/fe66c7a7-...`；11 个更新于 12-22，2 个更新于 12-24。
- **4 个畸形 slug**：`conceptyang-yu-zhi-gong`、`concept:renongshujing`、`concept funü xingzheng guanli`、`concept Song-zi-fan-xiang`。
- 376 页 slug 前缀与 `wiki_path` 类型不一致（如 slug `concept/nvbing-diaodong-zhuangang` vs wiki_path `entity/女兵调动转岗`）。
- 211 个文件夹（41 个顶层），`category_path` 深度只有 1 或 2。

## 1. 目标与不变式

1. **目录不变式**：`entity` / `concept` 页面不得停留在根目录；根目录只允许系统页（`index`、`summary`）。无法分类的页面进入显式 `待分类` 文件夹，而不是静默留在根。
2. **规划覆盖不变式**：taxonomy 每个 chunk 必须对 chunk 内**每个 slug** 给出结果；缺失视为 chunk 未完成（不缓存、不置 `TaxonomyDone`），补齐或显式降级后才算完成。
3. **保留用户修改**：已归档页面、用户手工移动过的页面、`last_edit_source` 非 pipeline 的页面默认不参与回填。
4. **出处可审计、可点击**：新增事实句带 `[第N页]` 标记；标记页码只能来自该页实际引用 chunk 的 locator 白名单；sidecar 记录 marker→文档/chunk/page 映射；点击打开原文并定位到该页。
5. **不静默降级**：无效标记、无法生成出处的页面必须记录降级信息，不得伪造链接或静默丢弃。
6. **迁移编号**：当前最高 000149；显示层预留 000150，本方案出处 sidecar 使用 000151（若先做出处，则两者顺延，避免撞号）。

## 2. Track A：目录归档（taxonomy）重构

### A1 防复发（生成侧，无模型成本）

**A1.1 chunk 覆盖校验**（`wiki_ingest_taxonomy.go`）

- 新增 `validateTaxonomyAssignments(chunk []wikiTaxonomyItem, assignments map[string][]string) (missing []string, unknown []string)`：
  - `missing`：chunk 内存在、输出里没有的 slug；
  - `unknown`：输出里存在、chunk 内没有的 slug（丢弃并 warn）。
- `parseTaxonomyAssignments` 返回结构不变；在 `planBatchTaxonomy` 每个 chunk 完成后调用校验：
  - `missing` 非空 → 该 chunk **不写 checkpoint、不计 planned、`complete=false`**；
  - 在同一轮内做一次纠错重试（把 `missing` slug 列表追加到重试提示，最多 2 次尝试/chunk），仍缺失则留待下一轮（checkpoint 机制已有，不破坏冻结树缓存键）。
- 显式空路径 `[]`：允许但计数；不再把 `entity/concept` 写到根——`resolvePlannedFolders` 对 `len(clean)==0` 的 slug 统一映射到可配置文件夹 `WEKNORA_WIKI_UNFILED_FOLDER`（默认 `待分类`，不存在则创建）。这样任何成功规划的 entity/concept 都有一个可见文件夹。

**A1.2 `TaxonomyDone` 语义收紧**（`wiki_ingest_progress.go:640-678`）

- `complete` 仅在「所有 chunk planned 且 coverage 校验 100%」时为 true；
- `persistPlannedTaxonomy` 写入 `PlannedFolders` 时同时写入 `待分类` 映射（不能因为空字符串被跳过）；
- 保持现有 partial resume 行为：未完成则 `TaxonomyDone=false`，下一轮只补未计划 chunk（checkpoint 复用）。

**A1.3 可观测性**

- 日志：`taxonomy chunk %d/%d coverage missing=%d`、`taxonomy unfiled fallback=%d`；
- 可选：给落入 `待分类` 的页面写 `wiki_page_issues`（复用现有 lint issue 表，前端可展示），便于人工整理。

### A2 存量回填（维护能力）

**A2.1 服务方法**（建议放在 `wiki_ingest` 或 `wiki_page` 服务）

```
RefileWikiRootPages(ctx, kbID string, tenantID uint64, req {cursor, limit, dryRun, onlySlugs}) (result, nextCursor, error)
```

- 选取：`wiki_pages WHERE knowledge_base_id=$kb AND deleted_at IS NULL AND (folder_id IS NULL OR folder_id='') AND page_type IN ('entity','concept')`（默认排除 `summary/index`；`last_edit_source` 非 pipeline/空 的页面默认跳过，`force=true` 可包含）；按 slug 排序游标分页（`slug > cursor`）。
- 构造 taxonomy items：`title` + `about`（优先 `summary`，否则正文前 120 字符去 markdown）。
- 复用 `planBatchTaxonomy`（chunk 60，`WEKNORA_WIKI_TAXONOMY_PARALLEL` 现有并行度）；**实现简化**：不写合成 checkpoint（`cp=nil`），断点续跑由调用方持有 HTTP `cursor` 分页完成（`next_cursor` 只在 `complete=true` 时推进）；完整计划时每页规划后再 `resolvePlannedFolders`/`MovePage`。
- `resolvePlannedFolders` 生成/复用文件夹；`MovePage`（`wiki_page.go`，仅 `UpdateMeta`，重算 `category_path/wiki_path/depth`，**不改正文、不 bump version**）。
- `dryRun=true`：只返回 `[{slug,title,path,folder_id}]` 与统计，不写 DB；同时输出未分配/显式空路径列表。
- 幂等：已归位页面不再选中；重复调用无副作用。

**A2.2 HTTP 接口**

- `POST /api/v1/knowledgebase/:kb_id/wiki/refile-root`（沿用 `OwnedWikiKBOrAdmin` 权限）
- body：`{ "dry_run": true, "cursor": "", "limit": 60, "force": false }`
- 响应：`{ "processed": 60, "planned": 58, "unfiled": 2, "applied": 60, "next_cursor": "entity/xxx", "items": [...] }`
- 同步单 chunk（1 次 ~60 slug 规划调用 ≈ 30–60s），由运维脚本循环调用直到 `next_cursor` 为空；不新增 worker 类型，避免改任务框架。222 上 994 页 ≈ 17 次调用。

**A2.3 测试**

- `validateTaxonomyAssignments` 单测：全覆盖 / 缺失 / 未知 slug / 显式空路径；
- `planBatchTaxonomy`：缺失 chunk 不缓存、`complete=false`、补齐后复用 checkpoint；
- `RefileWikiRootPages`：分页游标、dry-run 不写、apply 只改 folder/meta、已有归档页不动、用户编辑页默认跳过、`待分类` 兜底。

### A3 落地步骤（222）

1. 部署新二进制；
2. `dry_run=true` 全量跑一遍，人工抽查映射分布；
3. `dry_run=false` 分页跑完；
4. 验收 SQL：根页中 `entity/concept = 0`（仅剩 index/summary）；`version` 无变化；`folder_id` 全部非空；抽看页面内容未变。

## 3. Track B：逐句出处与原文链接（citations）重构

### B0 协议与存储

- **行内标记**：PDF 来源用 `[第N页]`；P0 只对 PDF 启用（有 `SourceLocator.Page` 的 chunk）。非 PDF（docx/slide/sheet/text/section/time）P0 不产出行内标记，保留页脚文档级来源，后续按 locator 类型扩展（`[第N段]` 等）。
- **sidecar**：迁移 `000151_wiki_page_citations.up.sql`，`wiki_pages` 增加 `citations JSONB NOT NULL DEFAULT '[]'`。结构（按正文出现顺序）：

```json
[
  {
    "index": 0,
    "marker": "第12页",
    "page": 12,
    "doc_id": "17fffa37-...",
    "chunk_ids": ["aa6cd84c-..."],
    "locator_hash": "...",
    "candidates": [{"doc_id": "...", "page": 12, "chunk_ids": ["..."]}]
  }
]
```

- **多文档同页歧义**：`candidates` 保留所有匹配的文档/页；渲染按 `index` 消费（正文第 n 个 `[第N页]` 对应 sidecar 第 n 条），多候选时优先取本页 `source_refs` 顺序的第一个，P1 可在 chip 上做文档下拉。
- **写入事务**：sidecar 与正文在同一次页面写事务提交（复用 `UpdatePage` / progress commit；需同步修改 `repository/wiki_page.go` 的更新列与 `wiki_page_write_snapshot` 的字段拷贝）。`wiki_page_contributions`（hub 路径）增加 `citations JSONB`（同一迁移或 000152），P0 先支持普通整页重写路径，hub 分节路径在 P1 跟进。

### B1 生成侧（reduce / `wiki_page_modify`）

1. **扩展 evidence 解析**：`resolveCitedChunks`（`wiki_ingest_cite.go:549-639`）改为返回 `map[chunkID]citedEvidence{Content, Pages []int, DocID}`，chunk 的 `SourceLocators` 已在 `ListChunksByID` 行上，无需额外查询。
2. **提示词注入**：`<new_information>` 里每个 chunk 块前加页码标签（如 `〔第12页〕`，页码来自该 chunk 的 locator；多页范围渲染 `第12–14页`）；同一文档下的 chunk 仍按现有格式。
3. **提示词协议**（`internal/agent/prompts_wiki.go:400-419, 463-482`）：
   - 替换「No Inline Chunk IDs」为：chunk 句柄（`[c003]`）仍禁止输出；**事实句（时间/地点/人物/事件/数字）必须以 `[第N页]` 结尾**，N 只能取提示词中该页 chunks 提供的页码；无页码支持的陈述改写为不精确表述或删除；
   - 保留原有 SUMMARY 首行、编译者口吻、`[[slug|title]]` 规则；
   - 续写提示 `WikiPageModifyContinuationPrompt` 补一句：标记格式与上文一致。
4. **清理兼容**：`stripWikiInlineChunkCitations`（`wiki_page.go:31`）只剥离 `[cNNN]`，不得剥离 `[第N页]`；`slugHandles` 不影响页码标记。

### B2 校验、降级与落库

1. **提取与校验**（新文件 `wiki_ingest_citations.go`）：
   - `extractCitationMarkers(content) []{Index, Page, Start, End}`：正则 `\[第(\d+)页\]`；
   - **页码白名单**：本页可用页码集合 = 本轮 additions 提供的 chunk 页码 ∪ 既有页面 remaining chunks 的页码（retract 场景排除被撤文档）；越界页码为 `invalid`。
   - **事实句缺失抽样**（可选、先只观测）：按句切分，统计含数字/年份/人名/地名的句子无标记比例，记录指标，不阻断（P2 再决定是否 strict）。
2. **处置策略**（避免把整篇文档烧成 failed）：
   - 有 invalid 页码：先做 1 次定向修复调用（只要求改正列出的 invalid 标记），成本可控；
   - 仍 invalid：**剥离 invalid 标记**并在 `wiki_pages.page_metadata` 写 `citation_degraded=true`、`citation_invalid_removed=N`（后续干净写入会清除这两个键），页面照常写入——显式降级而非静默；
   - 无任何标记：页面照常写入，sidecar 为空，指标记录（不阻断 P0；如产品要求强制，可加 `WEKNORA_WIKI_CITATION_STRICT` 开关，默认 off）。
   - 说明：原方案文档写「越界拒写」，但结合现有页预算耗尽会连坐整篇 failed 的机制，建议改为「修复一次 + 显式降级」，以免单页校验把长文档拖入终态失败。
3. **sidecar 构建**：
   - 逐标记匹配 `candidates`（同一页码可能来自多文档/多 chunk）→ 生成条目，`index` 为出现序号；
   - 与正文一起通过 progress commit 写入 `wiki_pages.citations`；
   - retract：正文重写时若仍残留被撤文档页标记，按 invalid 剥离，sidecar 同步过滤。
4. **思考过程防泄漏**（顺带）：`validateWikiRewrite`（reduce 输出）与 `validateSummaryLLMResult`（summary 输出）检测 `Let me analyze` / `Let me carefully` / `Let me process` / `<think` / `</think` / `Thinking Process`，命中即视为解析/质量失败重试，避免再次产生 0.3 中的坏页；prompt 系统规则也追加同款约束。

### B3 链接目标（点开原文）

- 端点：`GET /api/v1/knowledgebase/:kb_id/wiki/sources/*slug?index=<citation index>`（可选 `?doc_id=&page=` 供页面直接引用；**实现调整**：放在 `/sources/*slug` 而非 `/pages/*slug/source`，因 gin 不允许在通配段 `*slug` 下再挂子路径）
  - 校验：页面存在；`doc_id` ∈ 页面 `source_refs`（或 `citations[].candidates`）；返回 `{doc_id, page, chunk_ids, locator}` 或直接 302 到现有文档预览/文件代理并带 locate 参数；
  - 权限复用 wiki 页面读权限（与 `GetPage` 同一守卫）。
- 前端（P1）：
  - `WikiMarkdownBody.vue` / WikiBrowser 渲染层：扫描 sidecar，把正文第 n 个 `[第N页]` 替换为 citation chip（样式复用现有引用徽章）；点击调 `source?index=n` 打开文档预览并定位到该页（复用聊天引用已有 `ChatReferenceSourceView` locate 能力）；
  - 旧页面（sidecar 为空）：正文无 chip，页脚文档来源保留；显示「旧版构建：无逐行出处」提示；
  - 编辑态保持纯文本 `[第N页]`。

### B4 旧页面兜底（不动正文也能给出处）

- 新增只读接口/面板：**实现为** `GET .../wiki/evidence/*slug`（同样放在 `/sources` 旁，避开 gin 通配冲突）按 `chunk_refs` 批量取 chunk 的 `SourceLocators` 与 `Quote`，返回「参考原文片段」列表：`文档标题 · 第N页 · 引用片段`，每条可点开定位；
- 现有 3376 页有 `chunk_refs`，部署后立即获得页级证据列表；缺失 `chunk_refs` 的页面只显示文档级来源；
- 不伪造逐句关联：旧页面不生成 `[第N页]`；如需逐句出处，走可选回填任务（按 chunk 重新生成，成本高，默认不做）。

### B5 观测与测试

- 指标/日志：每页 `citation_count / sentence_count`、invalid 标记数、剥离降级页数、无出处文档比例；**已落日志**：reduce 写入 invalid 标记数（citation repair warn）、剥离降级数（`degraded: stripped N invalid page citation marker(s)`）；page_metadata 持久化 `citation_degraded / citation_invalid_removed` 供面板统计；
- 单测：marker 解析、白名单（含多文档同页）、修复/剥离降级、sidecar 与正文对齐、retract 清理、snapshot 写列；handler 鉴权；前端 chip 渲染与旧页降级。

## 4. Track C：附带数据修复

| 项 | 数量 | 方案 | 风险 |
|---|---|---|---|
| 泄漏思考过程页面 | 13 | 优先用新增的单页重建维护能力（按 `chunk_refs` 重跑 reduce）重写；或在 P1 前用编辑接口人工重写 3–5 个高频页（王震、彭德怀等） | 重建需注意冻结计划中这些页的 contributions；先备份 content 到 revisions |
| 畸形 slug | 4 | 规范化为 `concept/<slugify>`，同步改 `[[old|...]]` 正文引用、`source_refs` 不变，最后调用现有 `/wiki/rebuild-links` 重建 in/out links | 旧 slug 引用若在 summary/index 中需一并替换 |
| slug/wiki_path 不一致 | 372 | 实查不是缓存过期：`wiki_path/depth/category_path` 与 `page_type`+文件夹链自洽，问题是 **slug 前缀 ≠ page_type**（351 `concept/`→entity、12 `event/`→concept、6 `event/`→entity、3 `entity/`→concept）。已执行：351 页改 `page_type` 对齐 slug，21 页改 slug 前缀（`event/`→当前类型，3 `entity/`→`concept/`）并替换引用+rebuild-links；生成侧 `stabilizeExtractedIdentities`/`remapSlugUpdatesByIdentity` 纠正新条目前缀 | 已备份行；改名流程同畸形 slug |
| slug 字符集异常（空格/ü/é/撇号） | 66 | 已统一规范化为 `[a-z0-9/-]`：空格/下划线/撇号→`-`，`ü→v`、`é→e`、`í→i`、`á→a`（`concept/fünu-koushou-shi` 笔误按 `funv` 处理）；替换 ？页引用、SQL 改 slug+revisions、rebuild-links；生成侧 `normalizeWikiSlugCharset` 规范化新抽取 slug | 已备份到 `/tmp/slug_charset_backup.json`；验收 0 残留 |
| 根目录页面 | 1004 | Track A2 回填 | 先 dry-run |

## 5. 分期与工作量（粗估）

| 期 | 内容 | 估时 |
|---|---|---|
| **A-P0** | 覆盖校验 + 待分类兜底 + TaxonomyDone 语义 + `RefileWikiRootPages` + 分块接口 + 单测 | 1.5–2 天 |
| **A-P1** | 222 部署，dry-run 审查 → apply 归位 994 页；验收 | 0.5 天 + 运行时间（~17 次调用） |
| **B-P0** | 迁移 000151 + evidence 页码注入 + 提示词协议 + 校验/剥离降级 + sidecar 原子写入 + 单测 | 2–3 天 |
| **B-P1** | `/source` 端点 + 前端 chip/预览定位 + 旧页「无行内出处」提示 | 2 天 |
| **B-P2** | 旧页 chunk 证据列表接口 + 面板；指标；可选回填 | 1 天 |
| **C** | 13 坏页重建 + 4 slug 修复 + 376 wiki_path 重算 | 1 天（依赖单页重建能力） |

推荐顺序：**A-P0 → A-P1（先把根目录清干净）→ B-P0 → B-P1 → B-P2 → C**；C 的 13 个坏页可与 A-P1 并行准备（先备份 revisions）。

## 6. 风险与回滚

| 风险 | 影响 | 缓解 |
|---|---|---|
| 回填错误归档 | 页面进错文件夹 | dry-run 先审；映射可再调；MovePage 只改元数据、版本不变，可按记录回滚 |
| 覆盖校验导致 taxonomy 永不完成 | 文档卡在 taxonomy | 每 chunk 有限次纠错 + 2 轮后显式落 `待分类`（`complete=true`），不无限重试 |
| `[第N页]` 页码幻觉/多文档同页歧义 | 链接指错原文 | 白名单校验 + invalid 修复/剥离 + sidecar `candidates` 顺序消费 |
| 出处校验拖慢/阻断 reduce | 长文档失败 | 校验只做「白名单」硬门槛；缺失抽样先观测；不把校验失败直接升级为整篇终态失败 |
| 迁移撞号 | 无法启动 | 000150 显示层预留；本方案用 000151，若顺序变化两边统一顺延 |
| hub 页面（contributions 路径）未覆盖 | hub 页无行内出处 | P0 明确只覆盖整页重写路径；hub 路径的 sidecar 在 P1 补齐，旧 hub 页走 B4 证据列表 |

## 7. 待确认决策

1. 无法分类的 entity/concept 是落 `待分类` 文件夹（本方案要求），还是允许留在根目录？——建议 `待分类`，根目录只留 index/summary。
2. 回填是否默认排除 `last_edit_source` 为用户/手动的页面？——建议排除，`force=true` 才包含。
3. 出处校验越界时采用「修复 1 次 + 剥离并显式降级」还是原计划的「拒写该页」？——建议前者，避免单页拖入整篇终态失败。
4. 13 个泄漏思考过程的页面：立即用维护能力重建，还是先人工重写高频页？

## 8. 证据列表页码修复（2026-12-24 完成）

**根因**（两个独立问题）：

1. **无页码条目（9196 条引用，27%）**：扫描版 PDF（mineru_cloud + `pdf_force_scanned`）经 `sourceloc.Align` 对齐后，照片页/目录页等区间无 locator，按设计不猜页码。
2. **条目缺失（3402 条引用，269 页）**：wiki 页 `chunk_refs` 指向已不存在的 chunk（重新解析换 ID 所致），证据列表静默少条目。

**修复**：

- **数据回填（A）**：解析器切分时写入的 `<!-- Original PDF pages X-Y -->` 标记是解析器自身 ground truth；按标记给 2494 个无 locator 的 chunk 填粗粒度页码（区间起始页，`source_id=marker:pages-X-Y`，`mapping=coarse`）。222 上 dry-run 覆盖 100%，回填后引用页码覆盖 25093 → 34283。备份 `/tmp/locator_backfill_backup.txt`。
- **代码修复（B）**：`fillCoarseMarkerLocators`（`knowledge_source_locators.go`）在切分后对 locator 为空的 child/parent chunk 填 coarse locator，精确 locator 优先；新解析不再产生零页 chunk。
- **前端兜底（C）**：证据面板 `page=0` 显示「页码未知」（6 语言 i18n）。
- **死引用（D）**：按决策保留不动。

**验收**：`entity/ertuan` 215/215 有页码、`concept/jiceng-dangzuzhi` 450/450、全库 live chunk 无 locator=0；app/UI 均健康。提交 `2551c9469`+`bf541481b`，222 部署完成。

## 10. 失败任务显示修复（2026-12-26 完成）

**问题**：Wiki 终态失败（死信/停止）结算时 `finalizeSubtask` 仍把文档晋升为 `completed` 并清空 `error_message`——文件列表把 Wiki 生成失败的文档显示为「已完成」，用户无从发现（既有测试 `terminal_discard` 断言了此旧行为）。aa571ce0 事故即为该场景。

**修复**（提交 `719ab7504`+`ee31fb28d`，222 已部署）：
- `settleWikiClaim`：终态失败（reason 非空）且本次晋升为最后一槽时，事务内把刚晋升的行改回 `failed`，`error_message=types.WikiIngestFailurePrefix+reason`（守卫 completed+零 pending，重解析并发安全）。
- Lite 路径：`finalizeWikiSubtaskTerminal` + `KnowledgeRepository.MarkWikiIngestFailed` 同样标记。
- 恢复入口：`retryWikiDocument` 接受 `failed`-with-prefix 状态（内容/索引完好，重试 Wiki 即可；原有 chunks/index 校验不变），成功重试后 finalizeSubtask 正常晋升 completed。
- 回归测试：`TestWikiProgressTerminalFailureMarksDocumentFailed`（SQLite+PG 双方言）；4 个旧测试从「断言 completed」更新为「断言 failed」。

**审计其余入口**：`WikiDocumentRecovery` 面板、`DocumentProgress` 系统页 wiki 列本就显示 failed（无需改）；`ingestion_status` 现随 parse_status 显示 failed。

### 10.1 富化子任务终态失败也显示为失败（2026-12-27 完成）

**问题**：摘要 / 图谱 chunk·batch / 问题生成 / 多模态等富化子任务的终态失败，其错误只落在 span/结果里，`finalizeSubtask` 最后一次晋升仍写成 `completed` 并清空 `error_message`，文件卡片显示「已完成」（即上节的「遗留发现」）。

**机制**（提交 `9ad63d1e8`+`e1e7dc0e8`+`54ef3e9e0`，222 已部署）：
- 终态失败时在槽释放前把原因持久化为 `error_message=types.EnrichmentFailurePrefix+<source>: <err>`（`RecordSubtaskFailure`，守卫 processing/finalizing + 空消息，首个失败胜出）。只在「最后一次 asynq 尝试且本次会 drain」时写，可重试的中间失败不写。
- 晋升（`finalizeSubtask` / `CompleteProcessingWithoutSubtasks`）用 `CASE WHEN error_message LIKE 'Enrichment failed: %'` 决定 failed/completed 并保留原因；`SetFinalizing` 保留该标记、清除其它陈旧 error_message。仅前缀命中，故不影响既有「清理陈旧错误」语义与 Wiki 的独立标记。
- `RecordSubtaskFailure` **不进** `interfaces.KnowledgeRepository`，而由 `recordSubtaskFailure` 对具体仓库做能力断言（`subtaskFailureRecorder`）——富化 handler 持有该接口、大量测试替身以 nil 内嵌，直接提升方法会 nil panic；具体 `*knowledgeRepository` 实现并由编译期断言守护。
- 回归测试：`TestFinalizeSubtask_FailureMarkerPromotesFailed`、`TestSetFinalizingPreservesFailureMarker`、`TestCompleteProcessingWithoutSubtasksHonorsFailureMarker`、`TestRecordSubtaskFailureIsFirstWriterWins`（SQLite+PG）；`TestWikiProgressSettlementPromotionFailureRollsBack` 改为按 `processed_at` 识别晋升 UPDATE。

**UI 可见性**：失败卡片点「查看追踪」，`knowledgeSpansLastError` 优先展示失败 span 的 code/message，无 span 时回退展示文档 `error_message`，即能看到具体原因；无需前端改动。

**零回归**：repository 包全绿；service 包仅剩既有环境性失败（6 个已知 Wiki 测试 + `TestSentAttachment…`/`TestPostprocessJSONFallback`/`TestKnowledgePostProcessOptionalSummary`/`TestUserMachineReclaim…`/`TestFollowUpRecheck…`/`TestProcessWikiIngestProgressRateLimit…`，均在父提交 `ea0adedc6` 上同样失败）。

### 10.2 「任务未完成文档却已完成」的防复发修复（2026-12-27 完成）

**问题**：文档 `d032b510-…`（KB `30aca34a-…`）在 17:03:39 UTC 晋升 `completed` 时，Wiki 子任务仍在排队；随后 Wiki 槽被标 `cancelled/TASK_STALLED`，op `7794` 永久残留 `task_pending_ops`（`claimed_at` 停留在上次抢占），UI Wiki/Graph tab 一直转圈。

**根因（事实链）**：
1. 70 个槽 = 68 个 graph batch + 1 summary + 1 wiki。两次优雅重启取消了运行中的 graph batch；`extractGraphResilient` 在 ctx 取消后把截断 JSON 当作「不可解析」返回 `errGraphSkipped`，handler 随后 `return nil`，defer 按「成功」多释放了 3 次槽 → 第 70 次释放命中 `pending_subtasks_count=0` 把文档晋升 `completed`，而 Wiki 槽尚未释放（被 Sweep D 截杀，op 残留）。
2. `claim` 过期（`wikiClaimLifetime`）只在 `ClaimBatch` 重新抢占时生效；文档已终态后 op 无人再消费，`GetStats` 的 `PendingCount` 也不看 `claimed_at`，于是转圈永不结束。

**修复**（提交 `ed07c87bf`+`b980fdd42`，222 已部署，迁移 151→152）：
- **槽位幂等**：新表 `knowledge_subtask_slots(knowledge_id, attempt, slot_key)`（versioned `000152` / sqlite `000065`），`FinalizeSubtaskSlot` 在同事务内先 `ON CONFLICT DO NOTHING` 插入槽位，仅插入成功才递减；`FinalizeSubtask` 保持旧语义。`releaseSubtaskSlot` 以 `source` 作槽位键（`graph_batch[N]`、`graph_chunk[N]`、`question_batch[N]`、`question_legacy`、`summary`、`shortfall[i]`、`wiki:<PendingOpID>`）。Wiki 键按 op 而非 attempt，保证 `/wiki/retry`（复用 attempt、新 op）能释放新槽。`SetFinalizing`/`SeedKnowledgeFinalizingWithPendingOp` 播种时清理旧 attempt 槽位。
- **取消不再伪造成功**：`extractGraphResilient` 在模型调用失败后/半拆重试后先判 `ctx.Err()`，取消直接返回错误，不落到 `errGraphSkipped`；这一层与槽位幂等互为双保险。
- **不再永久转圈**：`GetStats` 用能力接口 `PendingCountExcludingStale`（`claimed_at IS NULL OR claimed_at >= now-lease`）统计；`DocumentProgressService.list` 的 pending 计数同样忽略过期 claim；`PendingCount` 语义不变。
- **孤儿 op 自愈**：housekeeping 新增 `reapOrphanWikiOps`——终态/已删除文档上超过租约的 `wiki:ingest/ingest` op 归档为死信（`wikiOrphanReason`）、把 `wiki_ingest_results` 的 running/pending 改 failed 并写 `dead_letter_id`（`/wiki/retry` 可恢复），再删队列行；扫描与事务内都复查文档仍处终态。
- **回归测试**：`knowledge_subtask_slot_test.go`（同槽二次释放不重复扣减、无键旧语义、新 attempt 清旧槽）、`wiki_ingest_progress_finalization_test.go` 的 `TestWikiProgressRetryNewOpOwnsFreshSlot`（双方言）、`extract_graph_cancel_test.go`（取消→`context.Canceled`，非 skip）、`knowledge_housekeeping_orphan_wiki_test.go`、`document_progress_test.go` 的 stale claim 用例、`task_queue_test.go` 的 `PendingCountExcludingStale`。
- **零回归**：`internal/application/repository` 与 `internal/database` 全绿；service 包失败集与父提交 `42bc60467` 完全一致（12 个既有环境性失败）。

**运行态观察**：部署后重启 worker 重新抢占到 op 7794（`claim_epoch=2`），正在重跑该文档的 Wiki Map（模型配额有波动，任务在重启后自动续跑）；`knowledge_subtask_slots` 表已随启动迁移创建。

## 9. 空文本文档死信修复 + 扫描件重解析（2026-12-25 完成）

**问题**：`20世纪50年代女兵进疆与新疆稳定.pdf`（4 页扫描件+OCR 层）上传时未带 mineru_cloud 覆盖项，docreader 按设计丢弃整页图的 OCR 文字层（防乱码），Go 侧 VLM 未启用 → chunk 只有图片链接（270 字符）→ `mapOneDocument` 在 `hasSufficientTextContent` 处跳过 → durable claim 未结算，stage handoff 每 10s 重投，10 次后死信（`failed, attempts=10`）。

**修复**：
- **代码**：`settleSkippedDocument`（`wiki_ingest.go`）——终态跳过（deleted/no chunks/insufficient text）立即 `SettleWikiIngestClaim(finalize=true, discard=true)`，不再无限交接直到死信；`progress==nil` 保留原 finalizing drain。单测 `TestSettleSkippedDocument`。提交 `82b78e2c6`，222 已部署。
- **数据**：该书经 `POST /knowledge/{id}/reparse`（mineru_cloud + pdf_force_scanned=true）重解析：14 chunk（13 有文字+精确 locator），OCR 文本干净；wiki 摄取 completed 24/24 页（王震、陶峙岳、女兵婚姻问题、屯垦戍边等 18 页引用该书），摘要页+出处 sidecar+行内 `[第N页]` 齐全；引用 59/59 全有页码。
