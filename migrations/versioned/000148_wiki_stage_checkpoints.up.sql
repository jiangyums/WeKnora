-- Map 阶段内容寻址检查点（Pass 0 段落抽取 / citation 批的原始 LLM 输出缓存，按文档键）。
-- 版本历史：fork 原有 000146/000147 与 upstream 撞号后改排为 148；本迁移幂等
-- （CREATE TABLE IF NOT EXISTS）：已应用过旧 146+147 的库直接跳过，新库一步建成。
CREATE TABLE IF NOT EXISTS wiki_ingest_stage_checkpoints (
    tenant_id BIGINT NOT NULL,
    knowledge_base_id VARCHAR(64) NOT NULL,
    knowledge_id VARCHAR(128) NOT NULL,
    stage VARCHAR(32) NOT NULL,
    input_hash VARCHAR(64) NOT NULL,
    payload JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, knowledge_base_id, knowledge_id, stage, input_hash)
);
