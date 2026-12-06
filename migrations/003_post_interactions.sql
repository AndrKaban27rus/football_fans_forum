CREATE TABLE post_likes (
    post_id bigint NOT NULL REFERENCES posts ON DELETE CASCADE,
    user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    PRIMARY KEY (post_id, user_id)
);

CREATE TABLE comments (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    post_id bigint NOT NULL REFERENCES posts ON DELETE CASCADE,
    author_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    parent_id bigint CHECK (parent_id < id),
    body text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 2000),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (post_id, id),
    FOREIGN KEY (post_id, parent_id) REFERENCES comments (post_id, id) ON DELETE CASCADE
);
CREATE INDEX comments_by_parent ON comments (post_id, parent_id) WHERE parent_id IS NOT NULL;

REVOKE ALL ON post_likes, comments FROM PUBLIC;
GRANT SELECT, INSERT, DELETE ON post_likes TO forum_app;
GRANT SELECT, INSERT ON comments TO forum_app;
GRANT USAGE ON SEQUENCE comments_id_seq TO forum_app;

ALTER TABLE post_likes ENABLE ROW LEVEL SECURITY;
ALTER TABLE post_likes FORCE ROW LEVEL SECURITY;
CREATE POLICY likes_read ON post_likes FOR SELECT TO forum_app USING (
    EXISTS (SELECT 1 FROM posts WHERE posts.id = post_likes.post_id)
);
CREATE POLICY likes_add ON post_likes FOR INSERT TO forum_app WITH CHECK (
    user_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM users WHERE users.id = post_likes.user_id AND email_verified_at IS NOT NULL)
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = post_likes.post_id)
);
CREATE POLICY likes_remove ON post_likes FOR DELETE TO forum_app USING (
    user_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = post_likes.post_id)
);

ALTER TABLE comments ENABLE ROW LEVEL SECURITY;
ALTER TABLE comments FORCE ROW LEVEL SECURITY;
CREATE POLICY comments_read ON comments FOR SELECT TO forum_app USING (
    EXISTS (SELECT 1 FROM posts WHERE posts.id = comments.post_id)
);
CREATE POLICY comments_add ON comments FOR INSERT TO forum_app WITH CHECK (
    author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM users WHERE users.id = comments.author_id AND email_verified_at IS NOT NULL)
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = comments.post_id)
);
