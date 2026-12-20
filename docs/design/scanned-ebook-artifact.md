# 扫描件解析后生成文字版电子书（EPUB）分支

状态：设计稿（待评审）　适用范围：`internal/application/service/knowledge_process.go`、`internal/infrastructure/docparser/`（新增 EPUB 打包器）、`internal/handler/knowledge_download.go`、知识库解析配置

## 1. 背景与插入点

扫描版文档经 MinerU 解析后，`convert()` 返回的 `ReadResult.MarkdownContent` 已是完整的文字版内容（版面、表格、阅读顺序都由 MinerU 还原）。当前这条文字只流向索引管道（分块 → 嵌入 → 检索），**没有任何面向用户的"文字版文档"产物**——用户上传一本扫描书，检索能力拿到了，但拿不到一本可阅读、可下载的文字版电子书。

本设计在处理管道中插入一个旁路分支，把 MinerU 的解析结果按原文页码打包成 EPUB 落存储，供用户下载。

精确插入点（`internal/application/service/knowledge_process.go`）：

```
convert()                                  ← StageDocReader，MinerU 在此被调用
ASR（音频专用）
normalize（HTML 表格 → GFM、换行规范化）    ← 约 1874 行
图片解析存储（ResolveAndStore）
buildSourceIndex（页码索引就绪）             ← 约 1954 行
【本分支：markdown 按页分段 → EPUB → 存储】  ← 新 StageEbook
分块 → 嵌入 → 多模态 → 摘要
```

选在 buildSourceIndex 之后：页码映射（`sourceIndex`，MinerU content_list 的 `page_idx` 经 `sourceloc.Align` 对齐到 markdown 区间）已就绪，分支直接消费；markdown 此时已规范化（表格是 GFM、标题干净），EPUB 质量最好。图片引用在生成 XHTML 时剥离（"文字版"即无图），与图片存储互不干扰。

## 2. 数据流

```
ReadResult.PageTexts（MinerU content_list 按 page_idx 分组；无 PageTexts 时回退 MarkdownContent + sourceIndex）
   │  触发条件（全部满足）：
   │    1. 解析引擎 ∈ {mineru, mineru_cloud}
   │    2. KB 配置开关开启（见 §4）
   │     （MinerU 输出不带 image_source_type，引擎 + 开关即触发条件）
   ▼
按页分组（优先 MinerU content_list 的 page_idx 直分组；无 PageTexts 时才回退 sourceIndex 区间切分）
   ├─ 页文本落盘 <名>.pages.json（metadata 记 page_texts_path），重建电子书无需重解析
   ▼
EPUB + TXT 双产出（纯 CPU，无模型调用）
   ├─ EPUB：每页一文件 page-N.xhtml，锚点 id="page-N"
   ├─ TXT：同源页文本纯文本，每页前加【第 N 页】标记行（跨书搜索用）
   ├─ 每页一文件 page-N.xhtml，锚点 id="page-N"（N = 原文页码，1-based）
   ├─ nav 文档 page-list：N → page-N.xhtml（阅读器按原文页码跳转）
   ├─ 章名 = "原文第 N 页"（该页首个标题非空时前缀标题文本）
   ├─ GFM 表格 → HTML table（阅读器渲染）
   ├─ 图片引用剥离（文字版无图；LaTeX 公式保留为文本）
   ▼
FileService.SaveBytes 落存储（与原文件同租户目录策略）
   ▼
Knowledge.Metadata 记录：ebook_file_path / ebook_txt_path / page_texts_path / ebook_generated_at / ebook_page_count
```

**页码分组（主路径）**：`ReadResult.PageTexts` 由 MinerU 转换器从 content_list 直接按 `page_idx` 分组填充（legacy / V1 / Tasks / Cloud 四个入口），页码归属直接来自版面分析——每段文字和原书同页，不经过任何文本匹配，因此不存在级联弃权（曾观测到 41 页连续块被 Align 跳过、整段文字塌进前一页）。电子书分支优先用它。页文本同时落盘为 `<名>.pages.json`，metadata 记 `page_texts_path`——以后重建电子书（换排版、修转换器）不必重解析。

**降级路径**：无 PageTexts（引擎不支持或 content_list 缺失）时回退 `segmentPagesByLocator`——用 sourceIndex 的 locator 区间切分，碎块归前一页；sourceIndex 也缺失则整篇一章。页码结构是增强不是前提。

## 3. EPUB 打包器（Go 侧，零新依赖）

EPUB 3 是 ZIP 容器，文件结构：

```
mimetype                  ← 首条目、stored（不压缩）
META-INF/container.xml    ← 指向 OPF
OEBPS/content.opf         ← manifest + spine（页文件顺序 = 原文页序）
OEBPS/nav.xhtml           ← toc + page-list（EPUB 3 导航文档）
OEBPS/page-N.xhtml        ← 原文第 N 页（锚点 id="page-N" 在文件首）
OEBPS/style.css           ← 基础排版（可选）
```

实现位置：`internal/infrastructure/docparser/epub_writer.go`（与解析器同包，复用 `archive/zip`，仓库已有 20+ 处使用）。要点：

- **每页一文件**：页码结构下 spine 即页序，阅读器目录即"按页码翻书"。页数通常几十到几百，文件数不构成问题。
- **page-list 是保留原文页码的标准机制**：`<nav epub:type="page-list">` 里每页 `<a href="page-N.xhtml">N</a>`，阅读器据此显示"第 N 页"跳转与进度。这是 EPUB 3 为印刷页映射设计的原生能力，不是自造轮子。
- **markdown → HTML 转换只覆盖我们自己产出的子集**：标题、段落、GFM 表格、行内代码。不引入通用 markdown 库（黑盒依赖），转换器小而可测；MinerU 产出的 markdown 结构已知（`normalizeMinerUMarkdown` 已保证标题/图片语法干净）。
- **opf 元数据**：标题取 `knowledge.Title`，identifier 取 knowledge.ID（重解析幂等覆盖同一本书）。
- **体积上限**：markdown 超限（如 5 MiB）拒绝打包并记日志，不产出半本电子书。

### TXT 双产出

电子书同时产出页码标记 TXT（`<原文件名去扩展名>.txt`）：与 EPUB 同源（同一份页文本），每页正文前加 `【第 N 页】` 标记行。用途与 EPUB 分工：**EPUB 用于读**（阅读器渲染、目录跳页），**TXT 用于搜**（多本书放同一文件夹即可跨书精确搜索，命中行看最近的页码标记就知道在哪页）。TXT 写入失败只记日志、不影响 EPUB（best-effort）；metadata 记 `ebook_txt_path`。当前下载端点只暴露 EPUB，TXT 作为导出产物供批量导出。
## 4. 触发与配置

- **KB 级开关**（沿用 `parser_engine_rules` 机制，与解析引擎选择同处）：`generate_ebook: true/false`，**默认 false**——给所有文档多产一个文件是额外存储开销，扫描件场景才需要。前端在 `KBParserSettings.vue` 的引擎下拉旁渲染该开关，仅当该行引擎为 `mineru`/`mineru_cloud` 时显示；组件被 KB 设置弹窗、上传确认对话框、Agent 编辑三处共用，因此一处实现即三处出现。
- 触发判定在分支入口做（引擎 + 扫描来源 + 开关），三者皆满足才执行。
- **与分层 OCR 方案的关系**（见 `scanned-document-ocr-layered.md`）：该方案落地后，第 1 层本地识别成功的扫描件同样满足"文字版已到手"，触发条件相应放宽为"解析结果含扫描页文字且开关开启"。本期先只覆盖 MinerU 路径。

## 5. 存储与下载暴露

- 存储：`FileService.SaveBytes(ctx, epubBytes, tenantID, fileName, false)`——**temp 必须为 false**：产物是永久下载品，temp=true 会被临时清理收集走（部署中实测踩过）。EPUB 与 TXT 两个文件都走此路径。metadata 键写入走 repo 的 metadata 列专用更新（`UpdateKnowledgeMetadata`），不能走整行保存——进度写路径（SaveParseProgress）不写 metadata 列，整行保存还会回退并发进度（实测踩过）。
- 下载：新增 `GET /knowledge/{id}/ebook`（handler 复用 `GetKnowledgeFile` 的鉴权链路：租户校验 + KB 归属 + 只读分享可下载）。无 artifact 时返回 404 与明确文案。
- 批量下载（`batch-download`）本期不改——电子书按单篇下载即可，避免批处理语义复杂化。

## 6. 失败语义与清理

- **best-effort，不阻断入库**：EPUB 打包/存储失败只记日志与 metadata（`ebook_error`），文档继续走分块 → 嵌入。电子书是旁路产物，与 ASR 那种硬依赖相反。StageEbook 记 `failed` 但不影响 ParseStatus。
- **重解析**：同一 knowledge 重解析时覆盖旧 EPUB（identifier 用 knowledge.ID，存储路径确定性生成），metadata 同步刷新。
- **删除清理**：knowledge 删除/重解析回滚时删除 artifact 文件，仿 `cleanupUnboundInlineImages` 的钩子位置；否则存储泄漏是本分支唯一的长期代价。
- **权限**：EPUB 内容 = 索引内容（同一份 markdown），不引入新的数据边界；下载鉴权完全复用原文件链路。

## 7. 验收标准

- MinerU 解析的扫描件（开关开启）：解析完成后 metadata 含 `ebook_file_path`，EPUB 可下载，`mimetype` 首条目 stored，page 文件数 = 原文页数，nav page-list 与页文件一一对应，表格以 HTML 渲染，正文无图片引用。
- 页码对齐抽样：随机取 5 页，EPUB page-N.xhtml 内容与 sourceIndex 标记的原文页 locator 区间一致（页码分段正确性的核心验收）。
- 开关关闭 / 非 MinerU 引擎 / 原生文本 PDF：分支不执行，零存储写入。
- EPUB 生成失败（超限/存储故障）：文档仍完成入库，ParseStatus 不受影响，metadata 记 `ebook_error`。
- sourceIndex 缺失：降级为整篇一章、page-list 为空，`ebook_page_based=false`，不失败。
- 重解析：旧 EPUB 被覆盖，无孤儿文件。
- 删除文档：artifact 文件同步删除。
- 单元测试钉住：markdown 子集 → HTML 转换（标题/表格/代码/图片剥离）、按页分段（碎块归页规则）、page-list 与 spine 一致性、首条目 stored。

## 8. 限制

- EPUB 不含图片（"文字版"的语义）；需要图文混排阅读的场景不在本期。
- markdown → HTML 转换器只覆盖自身产出的子集；MinerU 输出若含非常规语法（嵌套列表、定义列表）会按段落降级处理，不报错。
- 页码来自 MinerU 的 content_list 对齐，而非 PDF 物理页序；若原文 PDF 本身页序错乱（扫描时乱序装订），EPUB 页序跟随解析结果而非物理页——这在检索侧同样成立，行为一致。
- 语音/音频文档不走本分支（ASR 结果无"扫描件"语义，属另一类产物）。
- 电子书内容质量 = MinerU 解析质量；OCR 错字会原样进 EPUB（这是"文字版"的诚实边界，不是本分支能修的）。
