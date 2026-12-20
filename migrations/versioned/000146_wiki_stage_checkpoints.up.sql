-- Map 阶段内部的内容寻址检查点：段落抽取（Pass 0）与分块引用（citation）的
-- 原始 LLM 输出按输入哈希缓存。重启/重试时只补缺失的段落/批次，不重跑整段。
--
-- 缓存不是权威：身份预留、目录规划与计划落库仍照常执行，命中缓存只跳过 LLM 调用。
-- 键含输入哈希，源文档一旦变化（重建正文/配置改动）旧行不再命中，视为缺失重算。
-- 随 task_pending_ops 级联删除，生命周期与单次 Wiki ingest 领取绑定。
CREATE TABLE wiki_ingest_stage_checkpoints (
    pending_op_id BIGINT NOT NULL REFERENCES task_pending_ops(id) ON DELETE CASCADE,
    stage VARCHAR(32) NOT NULL,
    input_hash VARCHAR(64) NOT NULL,
    payload JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (pending_op_id, stage, input_hash)
);
