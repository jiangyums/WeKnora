-- Per-marker citation sidecar for wiki pages (see versioned/000151).
ALTER TABLE wiki_pages ADD COLUMN citations TEXT NOT NULL DEFAULT '[]';
