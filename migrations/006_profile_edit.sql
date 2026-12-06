ALTER TABLE users ADD COLUMN avatar_full bytea CHECK (octet_length(avatar_full) BETWEEN 1 AND 5242880);
GRANT UPDATE (name, avatar, avatar_full) ON users TO forum_app;
