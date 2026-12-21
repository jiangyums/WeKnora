DROP TRIGGER IF EXISTS wiki_pages_cascade ON wiki_pages;
DROP FUNCTION IF EXISTS wiki_drop_deleted_contributions();
DROP TABLE IF EXISTS wiki_page_contributions;
DROP TABLE IF EXISTS wiki_ingest_map_steps;
