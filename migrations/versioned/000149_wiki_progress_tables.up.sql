-- Upstream's 000146_wiki_ingest_map_steps and 000147_wiki_page_contributions were
-- skipped on databases already at the fork's old 147: golang-migrate keys on the
-- version number only, so the colliding 146/147 were treated as applied and the
-- tables never got created (production hit this: "relation wiki_ingest_map_steps
-- does not exist"). Create both idempotently so fresh and already-at-148 DBs
-- converge without a manual fix.
CREATE TABLE IF NOT EXISTS wiki_ingest_map_steps (
    pending_op_id BIGINT NOT NULL REFERENCES task_pending_ops(id) ON DELETE CASCADE,
    source_attempt INT NOT NULL,
    request_hash VARCHAR(64) NOT NULL,
    payload BYTEA NOT NULL,
    PRIMARY KEY (pending_op_id, source_attempt, request_hash)
);

CREATE TABLE IF NOT EXISTS wiki_page_contributions (
    page_id VARCHAR(36) NOT NULL REFERENCES wiki_pages(id) ON DELETE CASCADE,
    knowledge_id VARCHAR(128) NOT NULL,
    content TEXT NOT NULL,
    chunk_refs JSONB NOT NULL,
    PRIMARY KEY (page_id, knowledge_id)
);

CREATE OR REPLACE FUNCTION wiki_drop_deleted_contributions() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM wiki_page_contributions WHERE page_id = NEW.id;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS wiki_pages_cascade ON wiki_pages;
CREATE TRIGGER wiki_pages_cascade AFTER DELETE ON wiki_pages
    FOR EACH ROW EXECUTE FUNCTION wiki_drop_deleted_contributions();

-- Upstream's 000147 also ALTERs wiki_pages: ADD COLUMN contribution_version. That ALTER was
-- skipped on databases already at the fork's old 147 (golang-migrate keys on the
-- version number), so page writes failed with `column "contribution_version" does not
-- exist` until now. Add it idempotently so fresh and already-at-149 DBs converge.
ALTER TABLE wiki_pages ADD COLUMN IF NOT EXISTS contribution_version BIGINT NOT NULL DEFAULT 0;
