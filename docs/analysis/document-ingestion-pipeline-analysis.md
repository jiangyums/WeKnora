# 6.1 文档解析与入库流水线详细分析

> 分析基线：`upstream/main` @ `291ca9f57`（Tencent/WeKnora）
> 方法：只读静态源码分析，交叉验证仓库自带文档 `website-docs/02-architecture/03-document-pipeline.md`。
> 说明：本文以 upstream 为准；fork 的 `chunk:extract_batch`、图谱回填等差异不在本文范围内。

## 0. 一句话结论

WeKnora 的文档入库是**“HTTP 只落库 + Asynq 异步流水线”**：

```text
创建 Knowledge(pending)
  → document:process
  → docreader 解析
  → Go chunker 分块
  → 写 chunks + embedding + 向量/关键词索引
  → 图片多模态
  → postprocess 扇出（摘要/问题/图谱/Wiki）
  → pending_subtasks_count 归零
  → completed
```

核心设计不是“一条同步调用链”，而是：

- **状态机**：`pending → processing → finalizing → completed/failed/cancelled/deleting`
- **原子计数器**：`pending_subtasks_count` 决定何时真正完成
- **attempt 隔离**：重新解析会开新 attempt，旧任务全部跳过
- **Housekeeping 自愈**：worker 崩溃/Redis 丢任务后能回收僵尸状态

---

## 1. 入口层：三种创建方式

路由在 `internal/router/routes_knowledge.go`：

```go
kb.POST("/file",   ..., handler.CreateKnowledgeFromFile)
kb.POST("/url",    ..., handler.CreateKnowledgeFromURL)
kb.POST("/manual", ..., handler.CreateManualKnowledge)
```

配套管理端点：

```text
POST /knowledge/:id/reparse
POST /knowledge/:id/cancel-parse
POST /knowledge/batch-reparse
POST /knowledge/batch-delete
POST /knowledge/move
```

### 1.1 文件上传

`internal/application/service/knowledge_create.go`：

1. 扩展名校验（`isValidFileType` / `isSupportedImportExtension`）；
2. 拒绝视频；
3. 读取 KB 配置，FAQ KB 不允许文件上传；
4. 计算 MD5；
5. 去重查询 `CheckKnowledgeExists`；
6. 校验存储配额；
7. 解析 `process_config`，合并 KB 默认配置；
8. 创建 `Knowledge`：

```go
ParseStatus:  "pending"
EnableStatus: "disabled"
FileHash:     hash
```

9. `FileService.SaveFile` 写入存储后端；
10. 持久化 Knowledge 行；
11. 组装 `DocumentProcessPayload`；
12. 入队 `TypeDocumentProcess`：

```go
asynq.NewTask(types.TypeDocumentProcess, payloadBytes,
    asynq.Queue(types.QueueDefault),
    asynq.Timeout(...), // 默认 2h
    asynq.MaxRetry(3),
)
```

入队失败时：

- 文件已保存；
- Knowledge 行仍在；
- `ParseStatus` 置 `failed`；
- 可通过 reparse 重新触发。

### 1.2 URL 导入

`CreateKnowledgeFromURL` 先判断：

- URL 是“文件下载”还是“网页抓取”；
- 文件类走 `file_url` 逻辑；
- 网页类走 `docreader` 的 WebParser。

安全上做了三层 SSRF 防护：

1. Handler 层校验；
2. Service 层校验；
3. Worker 真正下载前再次校验（防 DNS 重绑定 / TOCTOU）。

### 1.3 手动创建

`CreateManualKnowledge`：

- 支持草稿；
- 发布时走 `triggerManualProcessing()`；
- 跳过 docreader，直接进入分块/索引管线；
- 复用同一套 `processChunks`。

### 1.4 去重

去重键：

```text
tenantID + kbID + type + fileName + fileType + fileSize + fileHash
```

注意：

- `failed` / `deleting` 不参与去重；
- `fileType` 参与判定，所以 `notes.md` 和 `notes.txt` 即使内容相同也视为两条；
- 数据源导入会按 `datasource_id + external_id` 缩小去重范围，保证重试幂等。

---

## 2. 存储层

`internal/types/interfaces/file.go` 定义 `FileService`：

```go
SaveFile / SaveBytes / GetFile / GetFileURL / DeleteFile / CopyFile
```

后端由 `NewFileServiceFromStorageConfig()` 选择：

```text
local / minio / cos / oss / s3 / tos / obs / ks3 / dummy
```

对象 Key 规则：

```text
{tenantID}/{knowledgeID}/{uuid或纳秒时间戳}{ext}
```

两个包装层：

- `backend_scoped.go`：多存储后端时加 `storage://{backendID}/{innerPath}` 前缀；
- `resource_catalog.go`：把物理路径注册为 `resource://{uuid}`，支持访问令牌和迁移。

---

## 3. 异步任务与队列

任务定义在 `internal/types/task.go`。

文档主任务：

```go
TypeDocumentProcess = "document:process"
QueueDefault        = "default"
MaxRetry(3)
Timeout 默认 2h（WEKNORA_DOCUMENT_PROCESS_TIMEOUT）
```

相关队列：

| 队列 | 用途 |
|---|---|
| `default` | 文档解析/分块/嵌入/索引 |
| `chat_attachment` | 会话临时附件 |
| `postprocess` | 后处理编排 |
| `summary` | 摘要、表格摘要、自动标签、KB 画像 |
| `multimodal` | 图片 OCR / VLM Caption |
| `question` | 问题生成 |
| `graph` | 图谱抽取 |
| `wiki` | Wiki 生成 |
| `low`（maintenance） | 批删/同步/克隆/重解析等 |
| `sync` | 数据源同步 |
| `memory` | 个人记忆抽取 |

6 个 worker 池的并发默认值：

```text
core=8, postprocess=2, enrichment=12, maintenance=4, shared=6, wiki=8
```

Lite 模式没有 Redis 时，`SyncTaskExecutor` 在进程内直接执行，并模拟重试/终态回调。

---

## 4. 核心 Worker：`ProcessDocument`

入口：

```go
// knowledge_process.go:1559
func (s *knowledgeService) ProcessDocument(ctx context.Context, t *asynq.Task) error
```

### 4.1 幂等与状态检查

```go
if knowledge.ParseStatus == finalizing { return nil }
if knowledge.ParseStatus == deleting   { return nil }
if knowledge.ParseStatus == cancelled  { return nil }
if knowledge.ParseStatus == completed  { return nil }
if attemptSuperseded(...)              { return nil }
if sourceReplaced(...)                 { return nil }
```

这些检查保证：

- 旧 attempt 不会写新数据；
- 已取消/删除的文档不会被重新拉起；
- 重复投递不会重复处理。

### 4.2 状态提升

```go
ctx, saved, err := s.startProcessing(ctx, knowledge, payload.Attempt, ...)
```

把 `pending` 提升为 `processing`，并写 attempt。

### 4.3 处理配置合并

```go
processOverrides, configErr := knowledge.QueuedProcessOverrides(&payload)
eff := ResolveProcessConfig(kb, processOverrides)
```

可覆盖：

```text
ChunkingConfig / EnableMultimodel / VLMConfig / ASRConfig
QuestionGenerationConfig / GraphEnabled / ExtractConfig / ParserEngineRules
```

约束：

```go
eff.GraphEnabled = eff.GraphEnabled && eff.ExtractConfig.Enabled
```

并且按文件类型校验：

- 图片 → 必须配 VLM；
- 音频 → 必须配 ASR；
- 多模态 → 对象存储必须完整。

### 4.4 输入分支

`ProcessDocument` 支持四种输入：

1. `payload.FileURL != ""`：下载文件 → 存临时文件 → `convert()`；
2. `payload.URL != ""`：网页抓取 → `convert()`；
3. `len(payload.Passages) > 0`：直接分块，跳过 docreader；
4. 普通文件：`convert()`。

---

## 5. 解析：`convert()`

```go
// knowledge_process.go:2101
func (s *knowledgeService) convert(...)
```

### 5.1 阶段打点

```go
s.beginStage(ctx, knowledge.ID, types.StageDocReader, docInput)
```

失败时：

```go
s.failStage(... StageDocReader ...)
```

### 5.2 引擎选择

```go
engine := eff.ChunkingConfig.ResolveParserEngine(fileType)
reader := s.resolveDocReader(ctx, engine, fileType, isURL, mergedOverrides)
```

引擎目录在 `internal/infrastructure/docparser/engines.go`：

- `builtin`：gRPC/HTTP 调 Python docreader；
- `simple`：Go 原生解析 md/txt/csv/json/图片/音频；
- `anydoc`：cgo 链接 Rust anydoc，解析 office/pdf/epub；
- `weknoracloud` / `mineru` / `mineru_cloud` / `paddleocr_vl` / `paddleocr_vl_cloud`：HTTP 转换器。

docreader 服务端：

```text
docreader/proto/docreader.proto
Read / ReadStream / ListEngines
```

返回：

```go
ReadResult{
  MarkdownContent,
  ImageRefs,
  Metadata,
  IsAudio,
  AudioData,
}
```

统一产物是 **Markdown + 图片字节**。

### 5.3 音频 ASR

```go
if convertResult.IsAudio && len(convertResult.AudioData) > 0 {
    asrModel := s.modelService.GetASRModel(...)
    transcriptionResult := asrModel.Transcribe(...)
    convertResult.MarkdownContent = transcribedText
}
```

未配 ASR 直接失败。

### 5.4 HTML 表格归一化

```go
convertResult.MarkdownContent = chunker.NormalizeLineEndings(...)
convertResult.MarkdownContent = docparser.NormalizeHTMLTables(...)
```

把不同引擎输出的 HTML 表格统一成 GFM Markdown，方便后续 chunker 切分。

### 5.5 图片提取与转存

`docparser/image_resolver.go`：

1. 处理 `<!link>` 包装图、`data:` URI、HTML 内联 base64、裸 base64、docreader 返回的 `ImageRefs`；
2. 过滤图标级小图（宽高 < 64px 或 < 512B）；
3. `SaveBytes` 上传到当前 KB 的存储后端；
4. 重写 Markdown 中的图片引用；
5. `ResolveRemoteImages` 下载外部 `http(s)` 图片并转存；
6. `bindStoredImages` 绑定资源，保证共享 KB 图片可访问。

---

## 6. 分块：`chunker`

```go
chunkCfg := buildSplitterConfigFromChunking(eff.ChunkingConfig)

if eff.ChunkingConfig.EnableParentChild {
    pcResult := chunker.SplitParentChild(markdown, parentCfg, childCfg)
    // children -> ParsedChunk
    // parents  -> ParsedParentChunk
} else {
    splitChunks := chunker.Split(markdown, chunkCfg)
}
```

特点：

- 分块在 Go 侧完成，不依赖 docreader；
- 支持父子分块；
- 每个 chunk 带 `Start/End`（原文字符偏移）和 `ContextHeader`（标题面包屑）；
- 带 `SourceLocators`，用于引用定位/高亮。

---

## 7. 写库与索引：`processChunks`

```go
// knowledge_process.go:322
func (s *knowledgeService) processChunks(...)
```

### 7.1 父块

父子模式下：

- 父块写 `ChunkTypeParentText`；
- 维护 `PreChunkID/NextChunkID` 链表；
- 父块**只入 DB，不进向量索引**；
- 检索命中子块后回捞父块内容。

### 7.2 文本块

- 写 `ChunkTypeText`；
- 带 `StartAt/EndAt`、`ContextHeader`、`ParentChunkID`；
- `chunkService.CreateChunks` 批量写库。

### 7.3 向量/关键词索引

```go
indexContent := titlePrefix + chunk.EmbeddingContent()
indexInfo := &types.IndexInfo{
    Content: indexContent,
    SourceID: chunk.ID,
    SourceType: types.ChunkSourceType,
    ChunkID: chunk.ID,
    KnowledgeID: knowledge.ID,
    KnowledgeBaseID: kb.ID,
    IsEnabled: true,
}
retrieveEngine.BatchIndex(ctx, embeddingModel, indexInfoList)
```

关键点：

- 索引内容 = 标题 + 面包屑 + 正文；
- `BatchIndex` 由检索引擎实现（pgvector/ES/Qdrant/Milvus/...）；
- 索引失败会**补偿回滚**：删除已写 chunks + 清向量索引，避免半成品。

### 7.4 图片多模态扇出

```go
if eff.EnableMultimodel && len(storedImages) > 0 {
    enqueueImageMultimodalTasks(...)
}
```

每张图片一个 `TypeImageMultimodal` 任务，进 `multimodal` 队列。

### 7.5 索引完成状态

```go
finalizeIndexedKnowledgeState(...)
```

- 如果还有多模态/后处理要跑 → 保持 `processing`；
- 否则直接 `completed`；
- 同时置 `EnableStatus="enabled"`，此刻文档已可检索；
- 累计租户存储用量。

---

## 8. 后处理编排：`knowledge_post_process.go`

多模态全部完成（或没有多模态）后，入队：

```go
TypeKnowledgePostProcess
QueuePostProcess
```

### 8.1 计算 expectedSubtasks

```go
willSpawnSummary  := eff.SummaryEnabled && len(textChunks) > 0
willSpawnQuestion := len(textChunks) > 0 && kb.NeedsEmbeddingModel() && eff.QuestionGenerationConfig.Enabled
willSpawnWiki     := kb.IndexingStrategy.WikiEnabled && len(textChunks) > 0
graphChunks       := selectGraphChunks(textChunks)

expectedSubtasks = summary(0/1) + questionBatchCount + wiki(0/1) + graphTaskCount
```

### 8.2 原子提升状态

```go
promoted, err := s.knowledgeRepo.SetFinalizing(ctx, payload.KnowledgeID, expectedSubtasks)
```

- `expectedSubtasks == 0` → 快速路径直接 `completed`；
- 否则 `processing → finalizing`，写入 `pending_subtasks_count`。

### 8.3 扇出

| 子任务 | 队列 | 粒度 |
|---|---|---|
| `TypeSummaryGeneration` | `summary` | 每知识 1 个 |
| `TypeQuestionGeneration` | `question` | 每 20 chunk 一批 |
| `TypeChunkExtract` | `graph` | 每 chunk 1 个 |
| `TypeWikiIngest` | `wiki` | 防抖批量 |

每个子任务终态退出时调用：

```go
FinalizeSubtask(...)
```

原子递减 `pending_subtasks_count`，减到 0 自动升级 `completed`。

### 8.4 短缺协调

如果实际入队数少于计划数：

- 立即补偿递减差额；
- 防止文档永远卡在 `finalizing`。

### 8.5 detached finalize

```go
finalizeSubtaskDetached(...)
```

使用 `context.WithoutCancel` + 10s 超时，避免 worker 优雅退出时 ctx 取消导致计数丢失。

### 8.6 其他后处理

- **自动标签**：`knowledge:auto_tag`，summary 队列；
- **KB 画像刷新**：`kb:profile`，summary 队列，30s 窗口聚合；
- **摘要刷新**：分块编辑/启停/元数据变更后入队，带输入快照，防止旧摘要覆盖新摘要。

---

## 9. 状态机

`ParseStatus`：

```text
pending
processing
finalizing
completed
failed
deleting
cancelled
```

辅助状态：

```text
EnableStatus: enabled / disabled
SummaryStatus: none / pending / processing / completed / failed
```

状态流转：

```text
pending → processing → finalizing → completed
pending → failed
processing → failed / cancelled
finalizing → completed / failed
failed → pending (reparse attempt+1)
completed → pending (reparse attempt+1)
completed/failed → deleting
```

阶段级进度由 `knowledge_span_tracker.go` 维护：

```text
StageDocReader
StageChunking
StageEmbedding
StageMultimodal
StagePostProcess
```

Span 状态：

```text
pending / running / done / failed / skipped / cancelled
```

每次进度更新都会刷新心跳，供 Housekeeping 判断是否卡死。

---

## 10. 失败、重试、幂等

### 10.1 重试

- `TypeDocumentProcess`：`MaxRetry(3)`，初始 + 3 次重试 = 4 次尝试；
- 单次 `DocumentProcessTimeout` 默认 2h；
- docreader 调用另有 `WEKNORA_DOCREADER_CALL_TIMEOUT`，默认 30min；
- 非最后一次失败：返回错误交给 Asynq 重试；
- 最后一次失败：`ParseStatus=failed`，写 `ErrorMessage`。

### 10.2 幂等

- 已完成/已取消/删除中 → 直接跳过；
- `attemptSuperseded` → 旧 attempt 跳过；
- 源文件被替换 → 跳过；
- 数据库瞬时错误 → 返回错误重试，不直接 ack。

### 10.3 死信

Asynq 重试耗尽后：

- 写 `task_dead_letters`；
- 对 `document:process` 等关键任务，回写 `ParseStatus=failed`；
- 图片多模态、摘要、问题生成有独立状态，不污染主入库终态。

---

## 11. Housekeeping 自愈

`knowledge_housekeeping.go`，默认 5 分钟一轮。

### Sweep A：卡死知识恢复

三阶段过滤：

1. `parse_status IN (pending, processing, finalizing)` 且 `updated_at < cutoff`；
2. `filterByLastSpanActivity`：查 span 心跳，仍在阈值内则保留；
3. `filterOutQueued`：查 Asynq 是否有排队任务，有则保留。

判定卡死后：

- `ParseStatus=failed`；
- `pending_subtasks_count=0`；
- 关闭未完成 span，错误码 `TASK_STALLED`；
- 写 `error_message`，说明停在哪个阶段。

阈值：

```text
staleThreshold = max(1h, DocumentProcessTimeout) + 10min
```

### Sweep B：摘要卡死

`summary_status=processing` 超过 1h → `failed`。

### Sweep C：删除卡死

`parse_status=deleting` 超阈值且无队列任务 → `failed`，文档重新出现，可再次删除。

### Wiki 兜底

Wiki 持久队列未消费导致 `finalizing` 停住时，巡检会重新触发 Wiki；超过 48h 无进展按 Sweep A 回收。

---

## 12. 删除清理链路

`knowledge_delete.go`：

1. 标记 `ParseStatus=deleting`；
2. 取消 `pending/processing` 的下游任务；
3. errgroup 并行清理：
   - 向量/关键词索引；
   - Wiki；
   - Chunks；
   - 图谱；
4. 删除 Tag 关联；
5. 删除 Knowledge 行；
6. best-effort 删除物理文件 + 提取图片 + 回冲存储统计。

顺序是**先删行、后删文件**，失败可重试。

---

## 13. 配置与开关

### IndexingStrategy

```go
VectorEnabled  bool
KeywordEnabled bool
WikiEnabled    bool
GraphEnabled   bool
```

- `NeedsEmbedding() = Vector || Keyword`
- `NeedsChunks() = 任一开启`

### 处理配置

- KB 默认配置 + 单次上传 `process_config` 合并；
- 覆盖项持久化在 Knowledge 行上；
- reparse 时沿用。

### 关键环境变量

```text
WEKNORA_DOCUMENT_PROCESS_TIMEOUT
WEKNORA_DOCREADER_CALL_TIMEOUT
WEKNORA_ASYNQ_*_CONCURRENCY
WEKNORA_HOUSEKEEPING_ENABLED
```

---

## 14. 关键代码路径

| 环节 | 源码 |
|---|---|
| HTTP 入口 | `internal/handler/knowledge.go`、`internal/router/routes_knowledge.go` |
| 创建与入队 | `internal/application/service/knowledge_create.go` |
| 文件存储 | `internal/application/service/file/` |
| 解析基础设施 | `internal/infrastructure/docparser/`、`docreader/` |
| 主处理 | `internal/application/service/knowledge_process.go` |
| 配置合并 | `internal/application/service/knowledge_process_config.go` |
| 后处理 | `internal/application/service/knowledge_post_process.go` |
| 图片多模态 | `internal/application/service/image_multimodal.go` |
| 进度追踪 | `internal/application/service/knowledge_span_tracker.go` |
| 自愈 | `internal/application/service/knowledge_housekeeping.go` |
| 删除 | `internal/application/service/knowledge_delete.go` |
| 任务定义 | `internal/types/task.go` |

---

## 15. 风险与技术债务

### 事实

- 链路长：创建 → docreader → chunking → embedding → multimodal → postprocess → finalizing，跨多个队列和 worker 池。
- 状态多：`ParseStatus` 7 种 + `EnableStatus` + `SummaryStatus`。
- 依赖多：docreader、存储后端、embedding 模型、向量库、VLM/ASR、Neo4j、Wiki 模型。
- 重试与幂等靠 `attempt` + `pending_subtasks_count` + span 心跳。

### 推断

- **排障成本高**：一个文档卡住可能涉及队列、worker、docreader、模型、存储、housekeeping 多个环节。
- **测试覆盖难度大**：需要模拟多种失败/重试/取消/删除竞态。
- **配置组合爆炸**：KB 默认 + 上传覆盖 + 引擎规则 + 多模态/ASR/VLM/图谱开关。
- **半成品回滚**：索引失败会删 chunks，但多模态/后处理阶段的回滚依赖计数器与 housekeeping。

### 未知

- 未运行构建/测试，无法确认当前分支的实际行为。
- 未逐文件审查 docreader 的 25+ 解析器实现。
- 未验证多存储后端/多向量库组合。

---

## 16. 总结

这条流水线的本质是：

> **把“解析、分块、索引、富化”拆成多个独立 Asynq 任务，用 `attempt` 保证代际隔离，用 `pending_subtasks_count` 保证终态收敛，用 span 心跳 + housekeeping 保证僵尸状态可恢复。**

它的优点是：

- 高吞吐、可水平扩展；
- 失败可重试；
- 各阶段解耦；
- 文档索引完成后即可检索，不必等富化完成。

代价是：

- 状态机复杂；
- 调试链路长；
- 依赖多；
- 对队列/Redis/worker 健康度敏感。

这也是为什么后面需要 `graph_rate_gate`、`model_pool`、`key_pool` 这些治理组件——它们都是在补这条长链路的稳定性和上游限流问题。
