ALTER TABLE posts ADD COLUMN deadline_at timestamptz;
CREATE INDEX posts_by_deadline ON posts (deadline_at) WHERE deadline_at IS NOT NULL;
GRANT DELETE ON posts TO forum_app;

ALTER POLICY posts_read ON posts USING (
    (deadline_at IS NULL OR deadline_at > statement_timestamp())
    AND NULLIF(current_setting('forum.viewer_id', true), '')::bigint IS NOT NULL
    AND (
        author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
        OR EXISTS (SELECT 1 FROM users WHERE users.id = posts.author_id AND NOT users.private)
    )
);
CREATE POLICY posts_delete_own ON posts FOR DELETE TO forum_app USING (
    author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
);

-- Only the schema owner can see expired rows for physical cleanup under forced RLS.
CREATE POLICY posts_cleanup_read ON posts FOR SELECT TO CURRENT_USER USING (deadline_at <= statement_timestamp());
CREATE POLICY posts_cleanup_delete ON posts FOR DELETE TO CURRENT_USER USING (deadline_at <= statement_timestamp());
CREATE FUNCTION public.purge_expired_posts() RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
    WITH removed AS (
        DELETE FROM public.posts WHERE deadline_at <= statement_timestamp() RETURNING 1
    )
    SELECT count(*) FROM removed;
$$;
REVOKE ALL ON FUNCTION public.purge_expired_posts() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.purge_expired_posts() TO forum_app;

ALTER TABLE comments ADD COLUMN deleted_at timestamptz;
ALTER TABLE comments DROP CONSTRAINT comments_body_check;
ALTER TABLE comments ADD CONSTRAINT comments_body_state CHECK (
    (deleted_at IS NULL AND char_length(body) BETWEEN 1 AND 2000)
    OR (deleted_at IS NOT NULL AND body = '')
);
GRANT UPDATE (body, deleted_at) ON comments TO forum_app;
CREATE POLICY comments_delete_own ON comments FOR UPDATE TO forum_app
USING (
    deleted_at IS NULL
    AND author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = comments.post_id)
)
WITH CHECK (
    deleted_at IS NOT NULL AND body = ''
    AND author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = comments.post_id)
);
