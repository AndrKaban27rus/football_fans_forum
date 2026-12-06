package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const feedPageSize = 20

var feedViewPattern = regexp.MustCompile(`^[A-Z2-7]{26}$`)

type feedPost struct {
	Post   post
	Author user
}

type feedPage struct {
	Posts   []feedPost
	Tag     string
	NextURL string
	ViewID  string
}

type feedCursor struct {
	Before *time.Time
	ID     int64
}

func readFeedCursor(value string) (feedCursor, bool) {
	if value == "" {
		return feedCursor{}, true
	}
	timestamp, idText, _ := strings.Cut(value, ",")
	before, err := time.Parse(time.RFC3339Nano, timestamp)
	id, ok := positiveID(idText)
	return feedCursor{Before: &before, ID: id}, err == nil && ok
}

func (a *app) freshFeed(w http.ResponseWriter, r *http.Request, viewer user) {
	query := r.URL.Query()
	cursor, ok := readFeedCursor(query.Get("before"))
	if !ok {
		http.Error(w, "Некорректная страница ленты", http.StatusBadRequest)
		return
	}
	var selected postTag
	if filter := query.Get("tag"); filter != "" {
		filter = "#" + strings.TrimPrefix(filter, "#")
		selected, ok = parseTag(filter)
		if !ok {
			http.Error(w, "Некорректный тег", http.StatusBadRequest)
			return
		}
	}
	posts, err := a.store.freshPosts(r.Context(), viewer.ID, selected.Key, cursor)
	if err != nil {
		a.failure(w, "feed_read_failed")
		return
	}
	data := feedPage{Posts: posts, Tag: selected.Label, ViewID: rand.Text()}
	if len(posts) > feedPageSize {
		data.Posts = posts[:feedPageSize]
		last := data.Posts[feedPageSize-1].Post
		next := url.Values{"before": {last.CreatedAt.UTC().Format(time.RFC3339Nano) + "," + strconv.FormatInt(last.ID, 10)}}
		if selected.Key != "" {
			next.Set("tag", selected.Label)
		}
		data.NextURL = "/feed?" + next.Encode()
	}
	a.render(w, http.StatusOK, page{View: "feed", Title: "Лента", Viewer: viewer, Feed: data})
}

func (s store) freshPosts(ctx context.Context, viewerID int64, key string, cursor feedCursor) ([]feedPost, error) {
	var posts []feedPost
	err := s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+postFields+`, u.handle, u.name, u.email_verified_at IS NOT NULL
			FROM posts p JOIN users u ON u.id = p.author_id
			WHERE (u.id = $2 OR NOT u.private)
				AND ($1::text = '' OR p.tag_keys @> ARRAY[$1::text])
				AND ($3::timestamptz IS NULL OR (p.created_at, p.id) < ($3, $4::bigint))
			ORDER BY p.created_at DESC, p.id DESC LIMIT $5`,
			key, viewerID, cursor.Before, cursor.ID, feedPageSize+1)
		if err != nil {
			return err
		}
		posts, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (feedPost, error) {
			var item feedPost
			err := row.Scan(append(item.Post.scanFields(), &item.Author.Handle, &item.Author.Name, &item.Author.Verified)...)
			return item, err
		})
		return err
	})
	return posts, err
}

func (a *app) recordFeedImpression(w http.ResponseWriter, r *http.Request, viewer user) {
	if !parseForm(w, r, "application/x-www-form-urlencoded", 1024) {
		return
	}
	id, ok := positiveID(r.PostForm.Get("post_id"))
	view := r.PostForm.Get("view_id")
	if !ok || !feedViewPattern.MatchString(view) {
		http.Error(w, "Некорректный показ", http.StatusBadRequest)
		return
	}
	if !a.allow(w, r, "feed_impression_user", strconv.FormatInt(viewer.ID, 10), 300, 600) {
		return
	}
	if err := a.store.recordImpression(r.Context(), viewer.ID, id, view); err != nil {
		a.failure(w, "feed_impression_failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s store) recordImpression(ctx context.Context, viewerID, postID int64, view string) error {
	return s.asViewer(ctx, viewerID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO post_impressions (viewer_id, post_id, view_id)
			SELECT $2, p.id, $3 FROM posts p JOIN users u ON u.id = p.author_id
			WHERE p.id = $1 AND (u.id = $2 OR NOT u.private)
			ON CONFLICT DO NOTHING`, postID, viewerID, view)
		return err
	})
}
