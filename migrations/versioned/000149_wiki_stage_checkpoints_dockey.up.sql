-- 检查点改为按「文档」键（tenant + kb + knowledge_id），而不是 pending_op_id：
-- dead-letter 恢复会新建一条 op 行，按 op 键的缓存会随旧行 cascade 丢失；改按文档键后，
-- 限流/归档恢复后的重跑仍能复用已完成阶段的内容寻址缓存，只补未完成的部分。
DROP TABLE IF EXISTS wiki_ingest_stage_checkpoints;
CREATE TABLE wiki_ingest_stage_checkpoints (
    tenant_id BIGINT NOT NULL,
    knowledge_base_id VARCHAR(64) NOT NULL,
    knowledge_id VARCHAR(128) NOT NULL,
    stage VARCHAR(32) NOT NULL,
    input_hash VARCHAR(64) NOT NULL,
    payload JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, knowledge_base_id, knowledge_id, stage, input_hash)
);
