ALTER TABLE posts
    ADD COLUMN tags text[] NOT NULL DEFAULT ARRAY['#футбол'],
    ADD COLUMN tag_keys text[] NOT NULL DEFAULT ARRAY['футбол'],
    ADD CONSTRAINT posts_tags_valid CHECK (
        cardinality(tags) BETWEEN 1 AND 8
        AND cardinality(tags) = cardinality(tag_keys)
        AND array_position(tags, NULL) IS NULL
        AND array_position(tag_keys, NULL) IS NULL
    );

ALTER TABLE posts NO FORCE ROW LEVEL SECURITY;
UPDATE posts p
SET tags = CASE WHEN u.handle = 'demo_northstand' AND p.id IN (
    SELECT z.id FROM posts z WHERE z.author_id = u.id ORDER BY z.id DESC LIMIT 2
)
    THEN ARRAY['#Zenit', '#РПЛ'] ELSE d.labels END,
    tag_keys = d.keys
FROM users u
JOIN (VALUES
    ('demo_northstand', ARRAY['#зенит', '#РПЛ'], ARRAY['зенит', 'рпл']),
    ('demo_redwhite', ARRAY['#Спартак', '#РПЛ'], ARRAY['спартак', 'рпл']),
    ('demo_armysector', ARRAY['#ЦСКА', '#РПЛ'], ARRAY['цска', 'рпл']),
    ('demo_railside', ARRAY['#Локомотив', '#РПЛ'], ARRAY['локомотив', 'рпл']),
    ('demo_greenblack', ARRAY['#Краснодар', '#РПЛ'], ARRAY['краснодар', 'рпл']),
    ('demo_rubin_kazan', ARRAY['#Рубин', '#РПЛ'], ARRAY['рубин', 'рпл']),
    ('demo_bluebridge', ARRAY['#Челси', '#АПЛ'], ARRAY['челси', 'апл']),
    ('demo_arsenal_press', ARRAY['#Арсенал', '#АПЛ'], ARRAY['арсенал', 'апл']),
    ('demo_kop_notes', ARRAY['#Ливерпуль', '#АПЛ'], ARRAY['ливерпуль', 'апл']),
    ('demo_barca_triangle', ARRAY['#Барселона', '#Ла_Лига'], ARRAY['барселона', 'ла_лига']),
    ('demo_madrid_cup', ARRAY['#Реал', '#Ла_Лига'], ARRAY['реал', 'ла_лига']),
    ('demo_inter_lines', ARRAY['#Интер', '#Серия_А'], ARRAY['интер', 'серия_а']),
    ('demo_bayern_flank', ARRAY['#Бавария', '#Бундеслига'], ARRAY['бавария', 'бундеслига']),
    ('demo_dortmund_wall', ARRAY['#Дортмунд', '#Бундеслига'], ARRAY['дортмунд', 'бундеслига']),
    ('demo_womens_game', ARRAY['#Женский_футбол'], ARRAY['женский_футбол']),
    ('demo_data_touch', ARRAY['#Футбольные_данные'], ARRAY['футбольные_данные']),
    ('demo_academy_path', ARRAY['#Академия'], ARRAY['академия']),
    ('demo_var_room', ARRAY['#VAR', '#судейство'], ARRAY['var', 'судейство'])
) AS d(handle, labels, keys) ON d.handle = u.handle
WHERE p.author_id = u.id AND u.email = d.handle || '@forum-demo.test';
ALTER TABLE posts FORCE ROW LEVEL SECURITY;
ALTER TABLE posts ALTER COLUMN tags DROP DEFAULT, ALTER COLUMN tag_keys DROP DEFAULT;
CREATE INDEX posts_by_freshness ON posts (created_at DESC, id DESC);
CREATE INDEX posts_by_tag ON posts USING gin (tag_keys);

CREATE TABLE post_impressions (
    viewer_id bigint NOT NULL REFERENCES users ON DELETE CASCADE,
    post_id bigint NOT NULL REFERENCES posts ON DELETE CASCADE,
    view_id text NOT NULL CHECK (view_id ~ '^[A-Z2-7]{26}$'),
    shown_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (viewer_id, post_id, view_id)
);
CREATE INDEX impressions_by_post ON post_impressions (post_id, shown_at);
REVOKE ALL ON post_impressions FROM PUBLIC;
GRANT SELECT, INSERT ON post_impressions TO forum_app;
ALTER TABLE post_impressions ENABLE ROW LEVEL SECURITY;
ALTER TABLE post_impressions FORCE ROW LEVEL SECURITY;
CREATE POLICY impressions_read ON post_impressions FOR SELECT TO forum_app USING (
    viewer_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = post_impressions.post_id)
);
CREATE POLICY impressions_insert ON post_impressions FOR INSERT TO forum_app WITH CHECK (
    viewer_id = NULLIF(current_setting('forum.viewer_id', true), '')::bigint
    AND EXISTS (SELECT 1 FROM posts WHERE posts.id = post_impressions.post_id)
);
