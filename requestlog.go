package main

import (
	"context"
	"crypto/rand"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type requestLogKey struct{}

type requestLogDetails struct{ userID int64 }

func setRequestUser(ctx context.Context, id int64) {
	if details, ok := ctx.Value(requestLogKey{}).(*requestLogDetails); ok {
		details.userID = id
	}
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w.Header().Set("X-Request-ID", rand.Text())
		details := &requestLogDetails{}
		r = r.WithContext(context.WithValue(r.Context(), requestLogKey{}, details))
		response := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(response, r)
		if response.status == 0 {
			response.WriteHeader(http.StatusOK)
		}
		attrs := []slog.Attr{
			slog.String("request_id", w.Header().Get("X-Request-ID")),
			slog.String("method", r.Method),
			slog.String("route", r.Pattern),
			slog.Int("status", response.status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.String("protocol", r.Proto),
			slog.Int64("response_bytes", response.bytes),
		}
		if r.ContentLength >= 0 {
			attrs = append(attrs, slog.Int64("request_bytes", r.ContentLength))
		}
		if details.userID != 0 {
			attrs = append(attrs, slog.Int64("user_id", details.userID))
		}
		if origin := r.Header.Get("Origin"); len(origin) > 0 && len(origin) <= 256 {
			if _, err := parseOrigin(origin); err == nil || origin == "null" {
				attrs = append(attrs, slog.String("origin", origin))
			}
		}
		if contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && len(contentType) <= 96 {
			attrs = append(attrs, slog.String("content_type", contentType))
		}
		for _, field := range []string{"id", "comment"} {
			if id, ok := positiveID(r.PathValue(field)); ok {
				if field == "id" {
					attrs = append(attrs, slog.Int64("post_id", id))
				} else {
					attrs = append(attrs, slog.Int64("comment_id", id))
				}
			}
		}
		if query := logQuery(r); len(query) > 0 {
			attrs = append(attrs, slog.GroupAttrs("query", query...))
		}
		if form := logForm(r.PostForm); len(form) > 0 {
			attrs = append(attrs, slog.GroupAttrs("form", form...))
		}

		level := slog.LevelInfo
		if response.status >= 500 {
			level = slog.LevelError
		} else if response.status >= 400 {
			level = slog.LevelWarn
		}
		log.LogAttrs(r.Context(), level, "http_request", attrs...)
	})
}

func logQuery(r *http.Request) []slog.Attr {
	query := r.URL.Query()
	attrs := logIDs(query, "through", "thread", "reply_through")
	if r.URL.Path == "/feed" {
		if value := query.Get("tag"); value != "" {
			if tag, ok := parseTag("#" + strings.TrimPrefix(value, "#")); ok {
				attrs = append(attrs, slog.String("tag", tag.Label))
			}
		}
		if cursor, ok := readFeedCursor(query.Get("before")); ok && cursor.Before != nil {
			attrs = append(attrs, slog.Int64("before", cursor.ID), slog.Time("before_time", cursor.Before.UTC()))
		}
	} else {
		attrs = append(attrs, logIDs(query, "before")...)
	}
	switch notice := query.Get("notice"); notice {
	case "registered", "verified", "resent", "profile_updated", "post_deleted":
		attrs = append(attrs, slog.String("notice", notice))
	}
	return attrs
}

func logForm(form url.Values) []slog.Attr {
	attrs := logIDs(form, "parent_id", "post_id", "before")
	switch state := form.Get("state"); state {
	case "like", "unlike":
		attrs = append(attrs, slog.String("state", state))
	}
	switch privacy := form.Get("privacy"); privacy {
	case "open", "closed":
		attrs = append(attrs, slog.String("privacy", privacy))
	}
	if form.Get("profile") == "1" {
		attrs = append(attrs, slog.Bool("profile", true))
	}
	return attrs
}

func logIDs(values url.Values, fields ...string) []slog.Attr {
	var attrs []slog.Attr
	for _, field := range fields {
		if id, ok := positiveID(values.Get(field)); ok {
			attrs = append(attrs, slog.Int64(field, id))
		}
	}
	return attrs
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(status int) {
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if w.status != 0 {
		return
	}
	// A proxied response includes the backend's ID after the frontend's local ID.
	if ids := w.Header().Values("X-Request-ID"); len(ids) > 1 {
		w.Header().Set("X-Request-ID", ids[len(ids)-1])
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	w.bytes += int64(n)
	return n, err
}
