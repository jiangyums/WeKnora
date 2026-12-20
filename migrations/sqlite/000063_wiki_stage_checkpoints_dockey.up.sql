-- 与 PostgreSQL 一致：改按文档键，跨 dead-letter 恢复复用缓存。
DROP TABLE IF EXISTS wiki_ingest_stage_checkpoints;
CREATE TABLE wiki_ingest_stage_checkpoints (
    tenant_id INTEGER NOT NULL,
    knowledge_base_id VARCHAR(64) NOT NULL,
    knowledge_id VARCHAR(128) NOT NULL,
    stage VARCHAR(32) NOT NULL,
    input_hash VARCHAR(64) NOT NULL,
    payload TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, knowledge_base_id, knowledge_id, stage, input_hash)
);
