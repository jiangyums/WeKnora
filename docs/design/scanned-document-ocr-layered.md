# 扫描版文档转文字版：分层混合 OCR 方案

状态：设计稿（待评审）　适用范围：`docreader/parser/pdf_parser.py`、`docreader/parser/image_preprocess.py`、`internal/application/service/image_multimodal.go`、`internal/infrastructure/docparser/engines.go`、知识库解析引擎配置

## 1. 背景与问题

扫描版 PDF / 图片型文档没有可用的原生文本层，必须经 OCR 才能进入检索。当前 WeKnora 处理扫描件有两条路径，都各有代价：

- **builtin 引擎**（docreader `PDFParser`）：逐页分类，扫描页渲染 JPEG 并标记 `image_source_type=scanned_pdf`，**最终 OCR 在 Go 侧用 VLM 逐页做**（`image_multimodal.go` 的 `vlmOCRScannedPDFPrompt`）。零外部依赖，但每页一次模型调用——大文档慢且贵，表格/版面还原弱，结果质量完全取决于租户的 VLM。
- **MinerU 引擎**（自建 / 云端，Go 原生调用）：MinerU 内部完成 OCR + 版面 + 表格 + 公式，输出高质量 Markdown，质量最好；但这是**外部 API 依赖**——云端按量付费且数据出域，自建要 GPU 运维。

此外有一个被忽视的事实：**RapidOCR（ONNX，Apache-2.0）已经在 docreader 镜像依赖里**，但目前只用于几何预处理（`image_preprocess.py` 摆正/裁边），并未承担文字识别。它能在 CPU 上秒级识别一页、零成本、数据不出域——只是没有版面分析能力。

本方案的目标：**让大部分纯文扫描件用本地 RapidOCR 免费识别，只有版面/表格/公式复杂的件才升级到 MinerU**，从而在质量不降级的前提下压低对外部 API 与 VLM 的调用量。

## 2. 方案总览：三层混合

```
第 0 层  原生文本层抽取（已有，text 页直接走，不变）
   │
   ▼  扫描页（image_source_type=scanned_pdf）
第 1 层  本地 RapidOCR 快速识别（新增）
   │     ├─ 置信度足够且无表格/复杂版面 → 直接产出 Markdown，结束
   │     └─ 置信度低 / 检出表格 / 多栏 / 公式 → 升级
   ▼
第 2 层  MinerU（自建或云端，已有）
   │     └─ 高质量 Markdown：版面、表格、公式、阅读顺序
   ▼
兜底     任一层失败回退下一层；最终回退 VLM 逐页 OCR（现状 builtin 路径）
```

决策发生在 docreader 侧（它持有页面图与 RapidOCR 引擎），Go 侧只消费最终的 `ReadResult.MarkdownContent`，无需感知中间层。

## 3. 各层职责

### 第 0 层：原生文本层（不变）

`PDFParser` 的逐页分类逻辑（图片面积覆盖率 ≥ `DOCREADER_PDF_SCAN_IMAGE_RATIO` 判为扫描页）保持不变。text 页继续走文本层 + 版面重建 + 嵌入图抽取。本方案只改变**扫描页**的处理。

### 第 1 层：本地 RapidOCR 识别（新增）

在 docreader 内新增一个扫描页识别步骤，复用 `image_preprocess.py` 已验证的 RapidOCR 引擎初始化经验（实例可变状态、`use_cls` 显式传参、阈值环境变量覆盖等坑都已踩过）。

- **输入**：扫描页 JPEG（现有渲染参数 DPI 200 / 质量 85 / 长边 2000px 不变）。
- **输出**：行级文本 + 每框置信度 + 框坐标（供轻量版面后处理）。
- **轻量版面后处理**（不引入版面分析模型，只做几何启发式）：
  - 按行 y 坐标聚类成行，行距聚类成段落；
  - 字号（框高）显著大于该页中位数 → 升为 Markdown 标题；
  - 行内 x 跨度接近页宽且含多个对齐列 → 标记为"疑似表格"，**不强行转 GFM**，交给第 2 层；
  - 多栏（行 x 起点呈双峰）→ 标记为"疑似多栏"，交给第 2 层。
- **升级判据**（任一命中即升级第 2 层）：
  1. 页面检出疑似表格；
  2. 页面检出疑似多栏；
  3. 整页平均置信度低于阈值（默认 0.6，可经环境变量覆盖）；
  4. RapidOCR 调用本身失败。
- 纯文、单栏、高置信的页直接产出 Markdown，**不进 Go 侧 VLM 队列**。

### 第 2 层：MinerU（已有，复用）

现有 `mineru_converter.go`（V1 Jobs / 4.1 Tasks / legacy `/file_parse` 三协议自动探测）与 `mineru_cloud_converter.go`（云端 batch）不动。第 1 层升级的页/文档整体交给选定的 MinerU 引擎，产出高质量 Markdown。

### 兜底：VLM 逐页 OCR（已有，保持）

任一层失败或未配置时，回退现状 builtin 路径（Go 侧 `image_multimodal.go` 对 `scanned_pdf` 来源用 `vlmOCRScannedPDFPrompt`）。这是质量上限低但可用性最高的最后一道门。

## 4. 实现要点

### docreader 侧（Python）

- 新增 `docreader/parser/scanned_ocr.py`：封装 RapidOCR 识别 + 轻量版面后处理 + 升级判据。引擎初始化照搬 `image_preprocess.py::_engine()` 的写法（进程级单例 + 锁）。
- 并发：复用 `preprocess_worker.py` 的子进程隔离思路——RapidOCR 推理放在受限子进程里（`DOCREADER_SCALED_OCR_*` 环境变量控制 worker 数 / 超时 / 内存），繁忙或超时用原图回退，不阻塞 gRPC 主池。
- 输出契约不变：识别结果作为 `Document.content`（Markdown）返回，扫描页不再生成图片引用（除非第 1 层失败回退渲染图）。`image_source_type` 仍为 `scanned_pdf`，`image_source_types` 逐图标记保持一致。

### Go 侧

- 无需新增 OCR 调用路径：第 1 层成功的扫描页，其 Markdown 直接进 `ReadResult.MarkdownContent`，走现有分块/向量化链路。
- `image_multimodal.go` 的 VLM OCR 仅在第 1 层未覆盖（升级到 MinerU 失败、或 KB 配置为仅 VLM）时触发，行为不变。
- 引擎注册：`builtin` 引擎内部完成第 0/1 层判定，第 1 层升级时按 KB 配置路由到 `mineru` / `mineru_cloud`（现有 `engines.go` 注册表不动，只是路由决策点前移到 docreader 侧或 Go 侧二选一，见 §6 开放问题）。

### 配置

知识库级解析设置新增一个策略字段（沿用现有 `parser_engine_rules` 机制）：

| 取值 | 含义 |
|---|---|
| `auto`（默认） | 第 1 层本地识别，复杂件升级 MinerU |
| `local_only` | 只用 RapidOCR，复杂件也硬识别（接受质量损失，换零外部调用） |
| `mineru_first` | 扫描件直接走 MinerU（现状行为） |
| `vlm_only` | 现状 builtin 路径（VLM 逐页） |

环境变量（docreader 侧，仿 `DOCREADER_PREPROCESS_*` 命名）：

| 变量 | 默认 | 说明 |
|---|---|---|
| `DOCREADER_SCALED_OCR_MAX_WORKERS` | 1 | RapidOCR 子进程并发 |
| `DOCREADER_SCALED_OCR_TIMEOUT_SECONDS` | 30 | 单页识别超时 |
| `DOCREADER_SCALED_OCR_MEMORY_MB` | 2048 | 子进程内存上限 |
| `DOCREADER_SCALED_OCR_MIN_SCORE` | 0.6 | 整页升级阈值 |

## 5. 回退与兜底

每一层失败都回退到下一层，最终回退 VLM：

1. RapidOCR 识别失败 / 超时 / 置信度过低 → 该页升级为 MinerU（若 MinerU 也不可用 → 回退 VLM）；
2. MinerU 整文档失败 → 回退 builtin 渲染 + VLM 逐页（现状路径）；
3. 任一层"部分成功"（如 100 页里 3 页升级）→ 只对失败页升级-successful 页保留第 1 层结果，不重做整文档。

回退必须幂等且不静默：每层结果写进 docreader 日志与 `ReadResult.Metadata`（如 `scanned_ocr.layer = local | mineru | vlm`），供排查与按层统计成本。

## 6. 开放问题（评审时定）

- **路由决策点放哪**：放 docreader 侧（第 1 层自己决定升级，但跨引擎路由要回 Go）或放 Go 侧（docreader 只输出"第 1 层结果 + 升级建议"，Go 决定是否调 MinerU）。倾向后者——引擎注册表与 MinerU 客户端都在 Go 侧，docreader 不该感知 MinerU。
- **表格/多栏检测的精度**：轻量启发式可能误判（把宽表格当正文、把单栏当多栏）。误判代价 = 多走一次 MinerU（贵但不出错）；漏判代价 = 表格结构丢失。倾向保守（宁可多升级）。
- **历史文档**：切换策略后旧文档不自动重解析，需用户重新触发（沿用既有"重新解析"语义）。

## 7. 验收标准

- 纯文单栏扫描件：全程零 MinerU 调用、零 VLM 调用，产出 Markdown 与 MinerU 路径质量相当（字符级准确率抽样 ≥ 95%）。
- 含表格扫描件：表格以 GFM Markdown 还原（经 MinerU 层）；无 MinerU 配置时回退 VLM 并标记。
- 混合 PDF（部分 text 部分 scanned）：text 页行为不变，scanned 页按分层处理。
- 大文档（≥100 页扫描件）：第 1 层路径下总耗时与 VLM 现状路径相比下降一个数量级（基准对比写入验收记录）。
- 任一层不可用（未装 RapidOCR / MinerU 不可达 / VLM 未配）都有明确回退与日志，不静默失败。

## 8. 限制与风险

- **RapidOCR 没有版面分析**：多栏阅读顺序、表格结构、公式它都给不了，第 1 层只解决"纯文扫描件免费识别"，不替代 MinerU。
- **模型语言覆盖**：PP-OCRv6 对中英文强，其他语种弱；非中英扫描件应直接走第 2 层（可加语种判据）。
- **镜像体积**：RapidOCR ONNX 模型已在依赖树（`rapidocr>=3.0`），不新增下载步骤，但镜像已含模型文件的事实要在文档里说清（许可见 `licenses/rapidocr-MODEL_LICENSES.md`）。
- **成本统计**：按层记录调用量（`scanned_ocr.layer`）是验证本方案收益的唯一手段，必须先有计数再谈优化。
