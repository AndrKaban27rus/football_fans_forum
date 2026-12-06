package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

func parsePostDeadline(local, offset string, now time.Time) (*time.Time, error) {
	if local == "" {
		return nil, nil
	}
	minutes, err := strconv.Atoi(offset)
	if err != nil || minutes < -14*60 || minutes > 14*60 {
		return nil, errors.New("Не удалось определить часовой пояс. Проверьте дату и время дедлайна.")
	}
	const layout = "2006-01-02T15:04"
	deadline, err := time.ParseInLocation(layout, local, time.FixedZone("", minutes*60))
	if err != nil || deadline.Format(layout) != local {
		return nil, errors.New("Укажите корректные дату и время дедлайна.")
	}
	if !deadline.After(now) {
		return nil, errors.New("Дедлайн должен быть в будущем.")
	}
	deadline = deadline.UTC()
	return &deadline, nil
}

func (a *app) deletePost(w http.ResponseWriter, r *http.Request, viewer user) {
	id, ok := positiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	err := a.store.deletePost(r.Context(), viewer.ID, id)
	if a.checkLookup(w, r, err, "post_delete") {
		redirect(w, r, "/me?notice=post_deleted")
	}
}

func (a *app) deleteComment(w http.ResponseWriter, r *http.Request, viewer user) {
	postID, validPost := positiveID(r.PathValue("id"))
	commentID, validComment := positiveID(r.PathValue("comment"))
	if !validPost || !validComment {
		http.NotFound(w, r)
		return
	}
	threadID, err := a.store.deleteComment(r.Context(), viewer.ID, postID, commentID)
	if a.checkLookup(w, r, err, "comment_delete") {
		path := "/posts/" + strconv.FormatInt(postID, 10)
		thread := strconv.FormatInt(threadID, 10)
		redirect(w, r, path+"?through="+thread+"&thread="+thread+"#comments")
	}
}

func (s store) deletePost(ctx context.Context, viewerID, postID int64) error {
	return s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, "DELETE FROM posts WHERE id = $1 AND author_id = $2", postID, viewerID)
		if err == nil && result.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return err
	})
}

func (s store) deleteComment(ctx context.Context, viewerID, postID, commentID int64) (int64, error) {
	var threadID int64
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE comments c SET body = '', deleted_at = statement_timestamp()
			WHERE c.id = $1 AND c.post_id = $2 AND c.author_id = $3 AND c.deleted_at IS NULL
				AND EXISTS (
					SELECT 1 FROM posts p JOIN users u ON u.id = p.author_id
					WHERE p.id = c.post_id AND (u.id = $3 OR NOT u.private)
				)
			RETURNING COALESCE(c.thread_id, c.id)`, commentID, postID, viewerID).Scan(&threadID)
	})
	return threadID, err
}

func (s store) purgeExpiredPosts(ctx context.Context) error {
	_, err := s.db.Exec(ctx, "SELECT public.purge_expired_posts()")
	return err
}
