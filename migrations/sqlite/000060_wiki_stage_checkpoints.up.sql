-- 与 PostgreSQL 共用领取代次和级联清理语义；payload 以文本保存原始 LLM 输出。
CREATE TABLE wiki_ingest_stage_checkpoints (
    pending_op_id INTEGER NOT NULL REFERENCES task_pending_ops(id) ON DELETE CASCADE,
    stage VARCHAR(32) NOT NULL,
    input_hash VARCHAR(64) NOT NULL,
    payload TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (pending_op_id, stage, input_hash)
);
