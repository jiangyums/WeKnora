DROP TABLE IF EXISTS wiki_ingest_stage_checkpoints;
CREATE TABLE wiki_ingest_stage_checkpoints (
    pending_op_id BIGINT NOT NULL REFERENCES task_pending_ops(id) ON DELETE CASCADE,
    stage VARCHAR(32) NOT NULL,
    input_hash VARCHAR(64) NOT NULL,
    payload JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (pending_op_id, stage, input_hash)
);
