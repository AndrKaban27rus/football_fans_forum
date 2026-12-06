package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

type store struct{ db *pgxpool.Pool }

type user struct {
	ID       int64
	Handle   string
	Name     string
	Email    string
	Verified bool
	Private  bool
}

type post struct {
	ID          int64
	Body        string
	CreatedAt   time.Time
	Likes       int64
	Comments    int64
	Liked       bool
	CanInteract bool
	HasImage    bool
	Tags        []string
	Deadline    *time.Time
	Own         bool
}

func (p *post) scanFields() []any {
	return []any{&p.ID, &p.Body, &p.CreatedAt, &p.Likes, &p.Comments, &p.Liked, &p.CanInteract,
		&p.HasImage, &p.Tags, &p.Deadline, &p.Own}
}

type comment struct {
	ID           int64
	Body         string
	CreatedAt    time.Time
	AuthorHandle string
	AuthorName   string
	ParentHandle string
	Own          bool
	Deleted      bool
}

type commentThread struct {
	Root         comment
	ReplyCount   int64
	Replies      []comment
	OlderReplies int64
	Open         bool
}

type discussionCursor struct {
	Through      int64
	Thread       int64
	ReplyThrough int64
}

const postFields = `p.id, p.body, p.created_at,
	(SELECT count(*) FROM post_likes l WHERE l.post_id = p.id),
	(SELECT count(*) FROM comments c WHERE c.post_id = p.id AND c.deleted_at IS NULL),
	EXISTS (SELECT 1 FROM post_likes l WHERE l.post_id = p.id AND l.user_id = $2),
	EXISTS (SELECT 1 FROM users v WHERE v.id = $2 AND v.email_verified_at IS NOT NULL),
	p.image IS NOT NULL, p.tags, p.deadline_at, p.author_id = $2`

const (
	discussionPageSize = 25
	replyPageSize      = 20
)

func (s store) checkRuntimeRole(ctx context.Context) error {
	var allowed bool
	err := s.db.QueryRow(ctx, `SELECT row_security_active('posts')
		AND row_security_active('post_likes') AND row_security_active('comments')
		AND row_security_active('post_impressions')
		AND pg_has_role(current_user, 'forum_app', 'USAGE')
		AND NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = current_user AND (rolsuper OR rolbypassrls))
		AND NOT EXISTS (SELECT 1 FROM pg_class WHERE oid IN ('posts'::regclass, 'post_likes'::regclass,
		    'comments'::regclass, 'post_impressions'::regclass)
			AND pg_has_role(current_user, relowner, 'MEMBER'))`).Scan(&allowed)
	if err != nil {
		return errors.New("cannot verify the application database role; check that migrations are applied")
	}
	if !allowed {
		return errors.New("application database role must inherit forum_app without ownership or RLS bypass")
	}
	return nil
}

func migrate(ctx context.Context, db *pgxpool.Pool) error {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(301528915)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS forum_migrations
			(name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, file := range files {
			var applied bool
			err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM forum_migrations WHERE name = $1)", file).Scan(&applied)
			if err != nil {
				return err
			}
			if applied {
				continue
			}
			sql, err := migrations.ReadFile(file)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", file, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO forum_migrations (name) VALUES ($1)", file); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s store) register(ctx context.Context, u user, salt, hash, verification []byte, avatar avatarImages) (bool, error) {
	created := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO users (handle, name, email, password_salt, password_hash, avatar, avatar_full)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING RETURNING id`,
			u.Handle, u.Name, u.Email, salt, hash, avatar.Thumbnail, avatar.Full).Scan(&u.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		created = true
		return putVerification(ctx, tx, u.ID, verification)
	})
	return created, err
}

func putVerification(ctx context.Context, tx pgx.Tx, userID int64, digest []byte) error {
	_, err := tx.Exec(ctx, `INSERT INTO email_verifications (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + interval '24 hours')
		ON CONFLICT (user_id) DO UPDATE SET token_hash = EXCLUDED.token_hash, expires_at = EXCLUDED.expires_at`,
		userID, digest)
	return err
}

func (s store) renewVerification(ctx context.Context, userID int64, digest []byte) (bool, error) {
	issued := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var verified bool
		if err := tx.QueryRow(ctx, `SELECT email_verified_at IS NOT NULL FROM users
			WHERE id = $1 FOR UPDATE`, userID).Scan(&verified); err != nil {
			return err
		}
		if verified {
			return nil
		}
		issued = true
		return putVerification(ctx, tx, userID, digest)
	})
	return issued, err
}

func (s store) verifyEmail(ctx context.Context, digest []byte) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var userID int64
		if err := tx.QueryRow(ctx, `SELECT u.id FROM users u JOIN email_verifications v ON v.user_id = u.id
			WHERE v.token_hash = $1 AND v.expires_at > now() AND u.email_verified_at IS NULL
			FOR UPDATE OF u`, digest).Scan(&userID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `DELETE FROM email_verifications
			WHERE user_id = $1 AND token_hash = $2 AND expires_at > now() RETURNING user_id`,
			userID, digest).Scan(&userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE users SET email_verified_at = now() WHERE id = $1", userID)
		return err
	})
}

func (s store) loginCredentials(ctx context.Context, email string) (int64, []byte, []byte, error) {
	var userID int64
	var salt, hash []byte
	err := s.db.QueryRow(ctx, "SELECT id, password_salt, password_hash FROM users WHERE email = $1", email).
		Scan(&userID, &salt, &hash)
	return userID, salt, hash, err
}

func (s store) startSession(ctx context.Context, userID int64, digest, previous []byte) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if previous != nil {
			if _, err := tx.Exec(ctx, "DELETE FROM sessions WHERE token_hash = $1", previous); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at)
			VALUES ($1, $2, now() + interval '7 days')`, digest, userID)
		return err
	})
}

func (s store) sessionUser(ctx context.Context, digest []byte, touch bool) (user, error) {
	var u user
	var lastSeen time.Time
	err := s.db.QueryRow(ctx, `SELECT u.id, u.handle, u.name, u.email, u.email_verified_at IS NOT NULL, u.private, s.last_seen_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > now() AND s.last_seen_at > now() - interval '24 hours'`,
		digest).Scan(&u.ID, &u.Handle, &u.Name, &u.Email, &u.Verified, &u.Private, &lastSeen)
	if err == nil && touch && time.Since(lastSeen) >= time.Minute {
		_, err = s.db.Exec(ctx, `UPDATE sessions SET last_seen_at = now() WHERE token_hash = $1
			AND expires_at > now() AND last_seen_at > now() - interval '24 hours'
			AND last_seen_at <= now() - interval '1 minute'`, digest)
	}
	return u, err
}

func (s store) endSession(ctx context.Context, digest []byte) error {
	_, err := s.db.Exec(ctx, "DELETE FROM sessions WHERE token_hash = $1", digest)
	return err
}

func (s store) checkRate(ctx context.Context, bucket, subject string, limit, windowSeconds int) (bool, error) {
	key := sha256.Sum256([]byte(subject))
	var attempts int
	err := s.db.QueryRow(ctx, `INSERT INTO rate_limits (bucket, subject, attempts, expires_at)
		VALUES ($1, $2, 1, now() + make_interval(secs => $3::integer))
		ON CONFLICT (bucket, subject) DO UPDATE SET
		attempts = CASE WHEN rate_limits.expires_at <= now() THEN 1 ELSE LEAST(rate_limits.attempts + 1, $4 + 1) END,
		expires_at = CASE WHEN rate_limits.expires_at <= now() THEN EXCLUDED.expires_at ELSE rate_limits.expires_at END
		RETURNING attempts`, bucket, key[:], windowSeconds, limit).Scan(&attempts)
	return attempts <= limit, err
}

func (s store) resetRate(ctx context.Context, bucket, subject string) error {
	key := sha256.Sum256([]byte(subject))
	_, err := s.db.Exec(ctx, "DELETE FROM rate_limits WHERE bucket = $1 AND subject = $2", bucket, key[:])
	return err
}

func (s store) purgeExpired(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now() OR last_seen_at <= now() - interval '24 hours';
		DELETE FROM email_verifications WHERE expires_at <= now();
		DELETE FROM rate_limits WHERE expires_at <= now()`)
	return err
}

func (s store) lookupProfile(ctx context.Context, handle string) (user, error) {
	var u user
	err := s.db.QueryRow(ctx, `SELECT id, handle, name, email_verified_at IS NOT NULL, private
		FROM users WHERE handle = $1`, handle).
		Scan(&u.ID, &u.Handle, &u.Name, &u.Verified, &u.Private)
	return u, err
}

func (s store) listProfiles(ctx context.Context) ([]user, error) {
	rows, err := s.db.Query(ctx, `SELECT handle, name, email_verified_at IS NOT NULL, private
		FROM users ORDER BY id DESC LIMIT 30`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (user, error) {
		var u user
		err := row.Scan(&u.Handle, &u.Name, &u.Verified, &u.Private)
		return u, err
	})
}

func (s store) avatar(ctx context.Context, handle string, full bool) ([]byte, error) {
	var avatar []byte
	err := s.db.QueryRow(ctx, "SELECT CASE WHEN $2 THEN COALESCE(avatar_full, avatar) ELSE avatar END FROM users WHERE handle = $1",
		handle, full).Scan(&avatar)
	return avatar, err
}

func (s store) updateProfile(ctx context.Context, userID int64, name string, avatar avatarImages) error {
	_, err := s.db.Exec(ctx, `UPDATE users SET name = $2, avatar = COALESCE($3, avatar),
		avatar_full = CASE WHEN $3::bytea IS NULL THEN avatar_full ELSE $4 END
		WHERE id = $1`, userID, name, avatar.Thumbnail, avatar.Full)
	return err
}
func (s store) setPrivacy(ctx context.Context, userID int64, private bool) error {
	_, err := s.db.Exec(ctx, "UPDATE users SET private = $2 WHERE id = $1", userID, private)
	return err
}

func (s store) asViewer(ctx context.Context, viewerID int64, action func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('forum.viewer_id', $1::bigint::text, true)", viewerID); err != nil {
			return err
		}
		return action(tx)
	})
}

func (s store) profilePosts(ctx context.Context, viewerID, authorID, before int64) ([]post, error) {
	var posts []post
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+postFields+`
			FROM posts p JOIN users u ON u.id = p.author_id
			WHERE p.author_id = $1 AND (u.id = $2 OR NOT u.private) AND ($3::bigint = 0 OR p.id < $3)
			ORDER BY p.id DESC LIMIT 26`, authorID, viewerID, before)
		if err != nil {
			return err
		}
		posts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[post])
		return err
	})
	return posts, err
}

func (s store) viewPost(ctx context.Context, viewerID, postID int64, cursor discussionCursor) (post, user, []commentThread, error) {
	var p post
	var author user
	var discussion []commentThread
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT `+postFields+`, u.handle, u.name, u.email_verified_at IS NOT NULL
			FROM posts p JOIN users u ON u.id = p.author_id
			WHERE p.id = $1 AND (u.id = $2 OR NOT u.private)`, postID, viewerID).
			Scan(append(p.scanFields(), &author.Handle, &author.Name, &author.Verified)...)
		if err != nil {
			return err
		}
		discussion, err = loadDiscussion(ctx, tx, viewerID, postID, cursor)
		return err
	})
	return p, author, discussion, err
}

func loadDiscussion(ctx context.Context, tx pgx.Tx, viewerID, postID int64, cursor discussionCursor) ([]commentThread, error) {
	rows, err := tx.Query(ctx, `SELECT c.id, c.body, c.created_at, u.handle, u.name, c.author_id = $4, c.deleted_at IS NOT NULL, replies.total
		FROM comments c JOIN users u ON u.id = c.author_id
		CROSS JOIN LATERAL (SELECT count(*) AS total FROM comments r
			WHERE r.post_id = c.post_id AND r.thread_id = c.id AND r.deleted_at IS NULL) replies
		WHERE c.post_id = $1 AND c.thread_id IS NULL AND ($2::bigint = 0 OR c.id <= $2)
			AND (c.deleted_at IS NULL OR replies.total > 0)
		ORDER BY c.id DESC LIMIT $3`, postID, cursor.Through, discussionPageSize+1, viewerID)
	if err != nil {
		return nil, err
	}
	threads, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (commentThread, error) {
		var t commentThread
		err := row.Scan(&t.Root.ID, &t.Root.Body, &t.Root.CreatedAt, &t.Root.AuthorHandle, &t.Root.AuthorName,
			&t.Root.Own, &t.Root.Deleted, &t.ReplyCount)
		t.Open = t.Root.ID == cursor.Thread
		return t, err
	})
	if err != nil {
		return nil, err
	}
	positions := make(map[int64]int, len(threads))
	var roots []int64
	for index, t := range threads {
		if t.ReplyCount > 0 && index < discussionPageSize {
			positions[t.Root.ID] = index
			roots = append(roots, t.Root.ID)
		}
	}
	if len(roots) == 0 {
		return threads, nil
	}
	replies, err := tx.Query(ctx, `SELECT root.id, r.id, r.body, r.created_at, u.handle, u.name, recipient.handle, r.author_id = $6
		FROM unnest($2::bigint[]) AS root(id)
		CROSS JOIN LATERAL (
			SELECT id, body, created_at, author_id, parent_id FROM comments
			WHERE post_id = $1 AND thread_id = root.id AND deleted_at IS NULL
				AND ($4::bigint = 0 OR root.id <> $3 OR id <= $4)
			ORDER BY id DESC LIMIT $5
		) r
		JOIN users u ON u.id = r.author_id
		JOIN comments parent ON parent.post_id = $1 AND parent.id = r.parent_id
		JOIN users recipient ON recipient.id = parent.author_id
		ORDER BY root.id, r.id DESC`, postID, roots, cursor.Thread, cursor.ReplyThrough, replyPageSize+1, viewerID)
	if err != nil {
		return nil, err
	}
	defer replies.Close()
	for replies.Next() {
		var rootID int64
		var reply comment
		if err := replies.Scan(&rootID, &reply.ID, &reply.Body, &reply.CreatedAt, &reply.AuthorHandle, &reply.AuthorName,
			&reply.ParentHandle, &reply.Own); err != nil {
			return nil, err
		}
		thread := &threads[positions[rootID]]
		if len(thread.Replies) == replyPageSize {
			thread.OlderReplies = reply.ID
			continue
		}
		thread.Replies = append(thread.Replies, reply)
	}
	for i := range threads {
		slices.Reverse(threads[i].Replies)
	}
	return threads, replies.Err()
}

func (s store) setLike(ctx context.Context, viewerID, postID int64, liked bool) (string, error) {
	const visible = `WITH visible AS (
		SELECT p.id, author.handle FROM posts p
		JOIN users author ON author.id = p.author_id
		JOIN users viewer ON viewer.id = $2 AND viewer.email_verified_at IS NOT NULL
		WHERE p.id = $1 AND (author.id = viewer.id OR NOT author.private)
	), change AS (`
	change := `DELETE FROM post_likes l USING visible v WHERE l.post_id = v.id AND l.user_id = $2`
	if liked {
		change = `INSERT INTO post_likes (post_id, user_id)
			SELECT id, $2 FROM visible ON CONFLICT (post_id, user_id) DO NOTHING`
	}
	var handle string
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, visible+change+`) SELECT handle FROM visible`, postID, viewerID).Scan(&handle)
	})
	return handle, err
}

func (s store) addComment(ctx context.Context, viewerID, postID int64, parentID *int64, body string) (int64, int64, error) {
	var id, threadID int64
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO comments (post_id, author_id, parent_id, thread_id, body)
			SELECT p.id, viewer.id, parent.id, COALESCE(parent.thread_id, parent.id), $4 FROM posts p
			JOIN users author ON author.id = p.author_id
			JOIN users viewer ON viewer.id = $2 AND viewer.email_verified_at IS NOT NULL
			LEFT JOIN comments parent ON parent.post_id = p.id AND parent.id = $3 AND parent.deleted_at IS NULL
			WHERE p.id = $1 AND (author.id = viewer.id OR NOT author.private)
			AND ($3::bigint IS NULL OR parent.id IS NOT NULL)
			RETURNING id, COALESCE(thread_id, id)`, postID, viewerID, parentID, body).Scan(&id, &threadID)
	})
	return id, threadID, err
}

func (s store) publish(ctx context.Context, authorID int64, body string, image []byte, tags []postTag, deadline *time.Time) (int64, error) {
	labels, keys := make([]string, len(tags)), make([]string, len(tags))
	for i, tag := range tags {
		labels[i], keys[i] = tag.Label, tag.Key
	}
	var id int64
	err := s.asViewer(ctx, authorID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO posts (author_id, body, image, tags, tag_keys, deadline_at)
			SELECT id, $2, $3, $4, $5, $6 FROM users WHERE id = $1 AND email_verified_at IS NOT NULL
			AND ($6::timestamptz IS NULL OR $6 > statement_timestamp()) RETURNING id`,
			authorID, body, image, labels, keys, deadline).Scan(&id)
	})
	return id, err
}

func (s store) postImage(ctx context.Context, viewerID, postID int64) ([]byte, error) {
	var image []byte
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT p.image FROM posts p JOIN users u ON u.id = p.author_id
			WHERE p.id = $1 AND (u.id = $2 OR NOT u.private) AND p.image IS NOT NULL`,
			postID, viewerID).Scan(&image)
	})
	return image, err
}
