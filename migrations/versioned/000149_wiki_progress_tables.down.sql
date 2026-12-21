DROP TRIGGER IF EXISTS wiki_pages_cascade ON wiki_pages;
DROP FUNCTION IF EXISTS wiki_drop_deleted_contributions();
DROP TABLE IF EXISTS wiki_page_contributions;
DROP TABLE IF EXISTS wiki_ingest_map_steps;
ALTER TABLE wiki_pages DROP COLUMN IF EXISTS contribution_version;

ALTER TABLE wiki_pages DROP COLUMN IF EXISTS contribution_version;
