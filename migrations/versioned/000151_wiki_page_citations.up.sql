-- Per-marker citation sidecar for wiki pages: the nth inline [第N页] marker in
-- wiki_pages.content maps to this JSON array. Existing pages default to [].
ALTER TABLE wiki_pages ADD COLUMN IF NOT EXISTS citations JSONB NOT NULL DEFAULT '[]'::jsonb;
