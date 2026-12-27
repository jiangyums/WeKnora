-- One row per released post-process subtask slot. The primary key makes the
-- release idempotent: a redelivered or cancelled-then-retried subtask handler
-- reuses its slot key, so the duplicate release is a no-op instead of
-- decrementing another subtask's slot and promoting the document while a real
-- subtask (e.g. the Wiki build) is still unfinished.
CREATE TABLE IF NOT EXISTS knowledge_subtask_slots (
    knowledge_id VARCHAR(128) NOT NULL,
    attempt      INTEGER NOT NULL,
    slot_key     VARCHAR(128) NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (knowledge_id, attempt, slot_key)
);
