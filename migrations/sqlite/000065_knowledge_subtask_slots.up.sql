-- One row per released post-process subtask slot (see versioned/000152).
CREATE TABLE IF NOT EXISTS knowledge_subtask_slots (
    knowledge_id VARCHAR(128) NOT NULL,
    attempt      INTEGER NOT NULL,
    slot_key     VARCHAR(128) NOT NULL,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (knowledge_id, attempt, slot_key)
);
