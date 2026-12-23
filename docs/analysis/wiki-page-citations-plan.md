# Wiki 页面逐句出处与原文链接重构方案

- 任务：T-20261223-002
- 分支：`refactor/wiki-reliability`
- 需求：wiki 页面**每一句事实性陈述都有出处**，出处可点击打开原文（PDF 页级锚点）核对。

## 0. 现状（为什么现在没有链接）

| 事实 | 位置 |
|---|---|
| 页面正文由 `wiki_page_modify` 一次成稿；现有系统提示**明确禁止**在正文输出 chunk 句柄（"No Inline Chunk IDs … NEVER output them in the page body"） | `wiki_ingest_batch.go` reduce 提示词 |
| 出处只存在页面级：`wiki_pages.source_refs`（文档级）+ 贡献表（chunk 级），**正文里没有任何可点链接** | `types/wiki_page.go:254` |
| 数据是齐的：每个 slug 的 update 已带 `SourceChunks`（chunk UUID），reduce 时已批量解析 chunk 内容进提示词；chunk 的 `SourceLocators` 有 PDF 页码 | `wiki_ingest_batch.go:2747-2758`、`types/source_locator.go` |
| 已有"引用原文"页（source/<doc> 段落页）与文档预览组件、locate 能力，但页面正文未接入 | wiki source-section 页、文档预览 |

## 1. 目标

- 事实句（时间/地点/人物/事件/数字）**必须**带行内出处；叙述性句子不强求；
- 出处渲染为可点链接：`文档标题 · 第 N 页`，打开原文预览并定位到该页；
- 出处必须**可验证**：页码只能来自该 slug 实际引用的 chunk 的 locator，禁止模型编造；
- 页面正文保持纯净 Markdown（编辑不破版），出处由渲染层插入。

## 2. 方案

### A. 生成侧（reduce / wiki_page_modify）

1. **页码映射进提示词**：reduce 现有的 SourceChunks 批量查询扩展为同时取 `SourceLocators`，把
   `chunk_id → 页码`（多页取范围，如 12–14）注入提示词（每个 slug 一次批量查询，成本可控）；
2. **新出处协议**（覆盖旧"永不输出 chunk ID"规则，仅对新构建生效）：
   - 模型对事实句插入行内标记 `[第N页]`（N 必须 ∈ 提供的页码集合）；
   - 提示词要求：每个时间/地点/人物/事件/数字陈述后必须跟一个标记；无对应页码的陈述改写为不精确表述或删除；
3. **校验门**（复用现有质量校验/表行守卫的拒写机制）：
   - 标记页码 ∉ 提供集合 → 拒写该页（保留旧版，按页预算重试）；
   - 事实句抽样无标记 → 拒写（可配置严格度，`WEKNORA_WIKI_CITATION_STRICT` 默认 on）；
4. **存储**：正文保留 `[第N页]` 纯文本标记（人类可读、diff 友好），另存 sidecar：
   `wiki_pages.citations JSONB [{chunk_id, page, locator_hash}]`（供渲染与审计）；贡献表记录不变。

### B. 链接目标（点开原文）

- 新增 wiki 源文档链接：`/api/v1/wiki/pages/{slug}/source?page=N`（或前端路由
  `/wiki/preview/{doc_id}?page=N`），按页面 `source_refs` 鉴权（页面已授权其文档）；
- 复用现有文档预览组件 + locate 能力（`ChatReferenceSourceView` 已能按 locator 定位页）；
- PDF 用页锚点；Word/表格用 block locator；无 locator 的旧文档回退"打开文档"（无页锚）。

### C. 前端

- wiki 页面查看器：正则替换 `[第N页]` → 链接 chip「第 N 页」（样式同引用徽章）；
- 编辑器：显示纯文本标记（避免链接破坏编辑）；
- 引用抽屉/页面元数据展示页码集合（`citations` sidecar 渲染"本页出处：第 3、12、45 页"）。

### D. 兼容与回填

- **旧页面**：无 citations → 查看器显示「本页无行内出处（旧版构建）」；可选回填任务
  （按 source_refs + chunk_refs 重算页码集合，仅补 sidecar，不改正文——成本次优先）；
- **source/<doc> 引用原文页**：本就逐段引用原文，标记为「已核对」并同样挂页码链接；
- **引用仅对新构建生效**，存量页面逐步回填。

### E. 观测

- 每页 `citation_count / sentence_count` 指标；拒写率（页码编造率）告警；
- 前端：带出处句子占比。

## 3. 分期

| 阶段 | 内容 |
|---|---|
| P0 | reduce 注入页码映射 + 提示词协议 + 校验门 + citations sidecar 存储（迁移 000151） |
| P1 | 链接端点（按页面鉴权开原文预览）+ 前端渲染 chip |
| P2 | 旧页面回填 sidecar + 观测指标 |

## 4. 风险

| 风险 | 缓解 |
|---|---|
| 模型编造页码 | 校验门拒写 + 页码集合白名单 |
| 出处密度拖慢生成/超输出预算 | 事实句才要求；标记极短；预算对齐现有 max_tokens |
| 旧页面体验不一致 | 回填 sidecar；文案说明 |
| 链接鉴权 | 复用页面 source_refs 授权；文件代理已有先例（#3022/#5069） |
