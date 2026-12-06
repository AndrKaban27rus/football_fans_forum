ALTER TABLE posts ADD COLUMN image bytea CHECK (octet_length(image) BETWEEN 1 AND 5242880);

ALTER TABLE comments ADD COLUMN thread_id bigint;

-- The schema owner backfills existing replies while the table is locked by this migration.
ALTER TABLE comments NO FORCE ROW LEVEL SECURITY;
WITH RECURSIVE threads(post_id, id, root_id) AS (
    SELECT post_id, id, id FROM comments WHERE parent_id IS NULL
    UNION ALL
    SELECT c.post_id, c.id, t.root_id
    FROM comments c JOIN threads t ON t.post_id = c.post_id AND t.id = c.parent_id
)
UPDATE comments c
SET thread_id = t.root_id
FROM threads t
WHERE c.post_id = t.post_id AND c.id = t.id AND c.parent_id IS NOT NULL;
ALTER TABLE comments FORCE ROW LEVEL SECURITY;

ALTER TABLE comments
    ADD CONSTRAINT comments_thread_fk FOREIGN KEY (post_id, thread_id) REFERENCES comments (post_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT comments_thread_valid CHECK ((parent_id IS NULL) = (thread_id IS NULL) AND thread_id <= parent_id);

CREATE INDEX comments_by_thread ON comments (post_id, thread_id, id DESC) WHERE thread_id IS NOT NULL;
CREATE INDEX comments_roots ON comments (post_id, id DESC) WHERE thread_id IS NULL;
