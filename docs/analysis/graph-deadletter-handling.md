# 图谱死信（chunk:extract_batch）处理说明

- 任务：T-20261223-003
- 配套提交：`26da99aab fix(graph): split-truncate retries and record skips instead of dead-lettering`

## 背景

`task_dead_letters` 里 `chunk:extract_batch` 曾积累 **2432 条**：图谱抽取对坏/截断 JSON
（`unexpected end of JSON input` 等）重试 4 次耗尽后归档死信，**这些 chunk 的实体/关系
永远没进图谱**（图谱空洞），且没有恢复入口。

## 修复（已上线）

1. **截断自适应**：抽取解析失败（截断/坏 JSON）时把内容**切半分别重抽**、合并节点/关系
   ——截断是尺寸问题，重放同样输入没用（`extractGraphResilient`，批处理与单 chunk 共用）；
2. **不再死信**：切半仍不可解析的批次**记为 skipped**（`graphOut["skipped"]`）并完成任务，
   空洞显式记录；传输/鉴权错误仍走正常重试；
3. 存量死信：用已有的 **knowledge-list 图谱 backfill**（`ProcessKnowledgeListGraphBackfill`，
   按文档把全部 chunk 重新分批入队）重跑涉及文档即可补洞——它重抽所有 chunk（含已成功的），
   成本 = 文档 chunk 数/批大小，可按文档分批执行。

## 操作（补存量）

1. 确认 `NEO4J_ENABLE=true`、目标 KB 图谱启用且有 summary 模型；
2. 对每个涉及文档触发 knowledge-list graph backfill（UI 批量入口或管理任务）；
3. 完成后这些死信可删除（文档级重抽已覆盖），或保留作审计。

## 效果

- 新失败不再产生死信（skipped 记录可观测）；
- 坏 JSON 批次的切半重抽显著提高成功率（长表格/密集 chunk 不再整批报废）；
- 2432 条存量按文档分批 backfill 即可收敛。
