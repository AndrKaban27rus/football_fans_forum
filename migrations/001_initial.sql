CREATE TABLE users (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    handle text UNIQUE NOT NULL CHECK (handle ~ '^[a-z0-9_]{3,30}$'),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 80),
    email text UNIQUE NOT NULL,
    password_salt bytea NOT NULL CHECK (octet_length(password_salt) = 16),
    password_hash bytea NOT NULL CHECK (octet_length(password_hash) = 32),
    avatar bytea NOT NULL CHECK (octet_length(avatar) BETWEEN 1 AND 2097152),
    email_verified_at timestamptz,
    private boolean NOT NULL DEFAULT false
);

CREATE TABLE email_verifications (
    user_id bigint PRIMARY KEY REFERENCES users ON DELETE CASCADE,
    token_hash bytea UNIQUE NOT NULL CHECK (octet_length(token_hash) = 32),
    expires_at timestamptz NOT NULL
);
CREATE INDEX email_verifications_expiry ON email_verifications (expires_at);

CREATE TABLE sessions (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    user_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    expires_at timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sessions_expiry ON sessions (expires_at);
CREATE INDEX sessions_last_seen ON sessions (last_seen_at);

CREATE TABLE rate_limits (
    bucket text NOT NULL,
    subject bytea NOT NULL,
    attempts integer NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (bucket, subject)
);
CREATE INDEX rate_limits_expiry ON rate_limits (expires_at);

CREATE TABLE posts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    author_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    body text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 5000),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX posts_by_author ON posts (author_id, id DESC);

REVOKE ALL ON users, email_verifications, sessions, rate_limits, posts FROM PUBLIC;
GRANT SELECT, INSERT ON users TO forum_app;
GRANT UPDATE (email_verified_at, private) ON users TO forum_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON email_verifications, sessions, rate_limits TO forum_app;
GRANT SELECT, INSERT ON posts TO forum_app;
GRANT USAGE ON SEQUENCE users_id_seq, posts_id_seq TO forum_app;

ALTER TABLE posts ENABLE ROW LEVEL SECURITY;
ALTER TABLE posts FORCE ROW LEVEL SECURITY;
CREATE POLICY posts_read ON posts FOR SELECT TO forum_app USING (
    NULLIF(current_setting('forum.viewer_id', true), '')::bigint IS NOT NULL
    AND (
        author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
        OR EXISTS (SELECT 1 FROM users WHERE users.id = posts.author_id AND NOT users.private)
    )
);
CREATE POLICY posts_publish ON posts FOR INSERT TO forum_app WITH CHECK (
    author_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM users WHERE users.id = posts.author_id AND email_verified_at IS NOT NULL)
);
