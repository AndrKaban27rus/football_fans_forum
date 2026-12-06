package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed web/*
var webFiles embed.FS

var pages = template.Must(template.New("base.html").Funcs(template.FuncMap{
	"actions": func(p post, profile bool, before int64) postActions {
		return postActions{Post: p, Profile: profile, Before: before}
	},
	"commentContent": func(c comment, postID int64, verified bool) commentContent {
		return commentContent{Comment: c, PostID: postID, CanReply: verified}
	},
	"replyWord": replyWord,
}).ParseFS(webFiles, "web/base.html"))

type postActions struct {
	Post    post
	Profile bool
	Before  int64
}

type commentContent struct {
	Comment  comment
	PostID   int64
	CanReply bool
}

func replyWord(count int64) string {
	if count%100 >= 11 && count%100 <= 14 {
		return "ответов"
	}
	switch count % 10 {
	case 1:
		return "ответ"
	case 2, 3, 4:
		return "ответа"
	default:
		return "ответов"
	}
}

type app struct {
	cfg       settings
	store     store
	log       *slog.Logger
	send      func(address, token string)
	work      chan struct{}
	dummySalt []byte
	dummyHash []byte
}

type page struct {
	View          string
	Title         string
	Error         string
	Notice        string
	Viewer        user
	Profile       user
	People        []user
	Posts         []post
	Post          post
	Before        int64
	Cursor        int64
	Discussion    []commentThread
	OlderComments int64
	Feed          feedPage
	Token         string
	Hidden        bool
	Own           bool
	BrowserAPI    string
}

func newApp(cfg settings, st store, log *slog.Logger, send func(string, string)) *app {
	salt := make([]byte, 16)
	rand.Read(salt)
	return &app{
		cfg: cfg, store: st, log: log, send: send,
		work: make(chan struct{}, 4), dummySalt: salt, dummyHash: hashPassword("", salt),
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.home)
	mux.HandleFunc("GET /register", a.registerForm)
	mux.HandleFunc("POST /register", a.register)
	mux.HandleFunc("GET /verify", a.verifyForm)
	mux.HandleFunc("POST /verify", a.verify)
	mux.HandleFunc("GET /login", a.loginForm)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.withUser(a.logout))
	mux.HandleFunc("GET /people", a.withUser(a.people))
	mux.HandleFunc("GET /feed", a.withUser(a.freshFeed))
	mux.HandleFunc("POST /feed/impressions", a.withUser(a.recordFeedImpression))
	mux.HandleFunc("GET /me", a.withUser(a.ownProfile))
	mux.HandleFunc("GET /me/edit", a.withUser(a.editProfileForm))
	mux.HandleFunc("POST /me/edit", a.withUser(a.editProfile))
	mux.HandleFunc("GET /profiles/{handle}", a.withUser(a.profile))
	mux.HandleFunc("GET /profiles/{handle}/avatar", a.withUser(a.avatar(false)))
	mux.HandleFunc("GET /profiles/{handle}/avatar/full", a.withUser(a.avatar(true)))
	mux.HandleFunc("POST /me/privacy", a.withUser(a.privacy))
	mux.HandleFunc("POST /me/verification", a.withUser(a.resend))
	mux.HandleFunc("POST /posts", a.withUser(a.publish))
	mux.HandleFunc("GET /posts/{id}", a.withUser(a.viewPost))
	mux.HandleFunc("GET /posts/{id}/image", a.withUser(a.viewPostImage))
	mux.HandleFunc("POST /posts/{id}/delete", a.withUser(a.deletePost))
	mux.HandleFunc("POST /posts/{id}/like", a.withUser(a.likePost))
	mux.HandleFunc("POST /posts/{id}/comments", a.withUser(a.commentOnPost))
	mux.HandleFunc("POST /posts/{id}/comments/{comment}/delete", a.withUser(a.deleteComment))
	if !a.cfg.apiMode {
		registerStaticAssets(mux)
	}
	mux.HandleFunc("GET /healthz", a.health)

	handler := http.Handler(mux)
	if a.cfg.apiMode {
		handler = apiCORS(a.cfg.origin, mux)
	} else {
		handler = frontendOriginGuard(a.cfg.origin, mux)
	}
	return logRequests(a.log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		siteHeaders(w.Header(), "", a.cfg.development)
		handler.ServeHTTP(w, r)
	}))
}

func (a *app) render(w http.ResponseWriter, status int, data page) {
	if a.cfg.apiMode {
		data.Viewer.Email = ""
		if data.View != "register" {
			data.Profile.Email = ""
		}
		w.Header().Set("X-Forum-Page", "1")
		writeJSON(w, status, data)
		return
	}
	body, err := renderPage(data)
	if err != nil {
		a.failure(w, "render_failed")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(body)
}

func renderPage(data page) ([]byte, error) {
	var body bytes.Buffer
	err := pages.Execute(&body, data)
	return body.Bytes(), err
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func redirect(w http.ResponseWriter, r *http.Request, location string) {
	if r.Method == http.MethodPost && r.Header.Get("Accept") == "application/json" {
		writeJSON(w, http.StatusOK, struct {
			Redirect string `json:"redirect"`
		}{Redirect: location})
		return
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (a *app) failure(w http.ResponseWriter, event string) {
	a.log.Error(event, "request_id", w.Header().Get("X-Request-ID"))
	http.Error(w, "Временная ошибка. Попробуйте ещё раз.", http.StatusInternalServerError)
}

func staticFile(path, mimeType string) http.HandlerFunc {
	data, err := webFiles.ReadFile(path)
	return func(w http.ResponseWriter, r *http.Request) {
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mimeType+"; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write(data)
	}
}

func registerStaticAssets(mux *http.ServeMux) {
	mux.HandleFunc("GET /static/forum.css", staticFile("web/forum.css", "text/css"))
	mux.HandleFunc("GET /static/forum.js", staticFile("web/forum.js", "text/javascript"))
}
func (a *app) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.store.db.Ping(ctx); err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) cookieName() string {
	if strings.HasPrefix(a.cfg.origin, "http://") {
		return "forum-dev-session"
	}
	return "__Host-session"
}

func (a *app) cookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName(), Value: value, MaxAge: maxAge, Path: "/",
		HttpOnly: true, Secure: a.cookieName() == "__Host-session", SameSite: http.SameSiteLaxMode,
	})
}

func (a *app) sessionDigest(r *http.Request) []byte {
	cookie, err := r.Cookie(a.cookieName())
	if err != nil {
		return nil
	}
	return tokenDigest(cookie.Value)
}

func (a *app) withUser(next func(http.ResponseWriter, *http.Request, user)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		digest := a.sessionDigest(r)
		if digest == nil {
			a.requireLogin(w, r)
			return
		}
		touch := r.Header.Get("Sec-Fetch-Site") != "cross-site"
		u, err := a.store.sessionUser(r.Context(), digest, touch)
		if errors.Is(err, pgx.ErrNoRows) {
			a.cookie(w, "", -1)
			a.requireLogin(w, r)
			return
		}
		if err != nil {
			a.failure(w, "session_read_failed")
			return
		}
		setRequestUser(r.Context(), u.ID)
		next(w, r, u)
	}
}

func (a *app) requireLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Error(w, "Сначала войдите в аккаунт", http.StatusUnauthorized)
}

func (a *app) ip(r *http.Request) string {
	return requestIP(r, a.cfg.proxy)
}

func (a *app) allow(w http.ResponseWriter, r *http.Request, bucket, subject string, limit, seconds int) bool {
	ok, err := a.store.checkRate(r.Context(), bucket, subject, limit, seconds)
	if err != nil {
		a.failure(w, "rate_limit_failed")
		return false
	}
	if !ok {
		a.log.Warn("rate_limited", "bucket", bucket, "request_id", w.Header().Get("X-Request-ID"))
		http.Error(w, "Слишком много попыток. Попробуйте позже.", http.StatusTooManyRequests)
	}
	return ok
}

func (a *app) reserveWork(w http.ResponseWriter) bool {
	select {
	case a.work <- struct{}{}:
		return true
	default:
		http.Error(w, "Сервис занят. Попробуйте ещё раз.", http.StatusServiceUnavailable)
		return false
	}
}

func parseForm(w http.ResponseWriter, r *http.Request, typ string, limit int64) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != typ {
		http.Error(w, "Неподдерживаемый тип формы", http.StatusUnsupportedMediaType)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if typ == "multipart/form-data" {
		err = r.ParseMultipartForm(limit)
	} else {
		err = r.ParseForm()
	}
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "Форма слишком большая", http.StatusRequestEntityTooLarge)
	} else {
		http.Error(w, "Некорректная форма", http.StatusBadRequest)
	}
	return false
}

func regularForm(w http.ResponseWriter, r *http.Request) bool {
	return parseForm(w, r, "application/x-www-form-urlencoded", formLimit)
}

func (a *app) registerForm(w http.ResponseWriter, _ *http.Request) {
	a.render(w, 200, page{View: "register", Title: "Регистрация"})
}

func (a *app) register(w http.ResponseWriter, r *http.Request) {
	if !a.allow(w, r, "register_ip", a.ip(r), 10, 3600) ||
		!parseForm(w, r, "multipart/form-data", registrationLimit) {
		return
	}
	defer r.MultipartForm.RemoveAll()
	u := user{
		Name:   strings.TrimSpace(r.PostForm.Get("name")),
		Handle: strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.PostForm.Get("handle")), "@")),
		Email:  strings.ToLower(strings.TrimSpace(r.PostForm.Get("email"))),
	}
	password := r.PostForm.Get("password")
	data := page{View: "register", Title: "Регистрация", Profile: u}
	if !validText(u.Name, 1, 80) || !handlePattern.MatchString(u.Handle) || !validEmail(u.Email) {
		data.Error = "Проверьте имя, ник и email."
		a.render(w, http.StatusBadRequest, data)
		return
	}
	if !validText(password, 8, 25) || password != r.PostForm.Get("password_repeat") {
		data.Error = "Пароль должен содержать от 8 до 25 символов. Оба пароля должны совпадать."
		a.render(w, http.StatusBadRequest, data)
		return
	}
	if !a.reserveWork(w) {
		return
	}
	defer func() { <-a.work }()
	avatar, err := uploadedAvatar(r.MultipartForm.File["avatar"])
	if err != nil {
		data.Error = err.Error()
		a.render(w, http.StatusBadRequest, data)
		return
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		a.failure(w, "password_salt_failed")
		return
	}
	token, digest, err := newToken()
	if err != nil {
		a.failure(w, "verification_token_failed")
		return
	}
	created, err := a.store.register(r.Context(), u, salt, hashPassword(password, salt), digest, avatar)
	if err != nil {
		a.failure(w, "registration_failed")
		return
	}
	if created {
		a.send(u.Email, token)
		a.log.Info("account_registered", "request_id", w.Header().Get("X-Request-ID"))
	}
	redirect(w, r, "/login?notice=registered")
}

func (a *app) verifyForm(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if tokenDigest(token) == nil {
		a.render(w, http.StatusBadRequest, page{View: "verify", Title: "Подтверждение почты", Error: "Ссылка недействительна или уже использована."})
		return
	}
	a.render(w, 200, page{View: "verify", Title: "Подтверждение почты", Token: token})
}

func (a *app) verify(w http.ResponseWriter, r *http.Request) {
	if !a.allow(w, r, "verify_ip", a.ip(r), 30, 900) || !regularForm(w, r) {
		return
	}
	digest := tokenDigest(r.PostForm.Get("token"))
	err := pgx.ErrNoRows
	if digest != nil {
		err = a.store.verifyEmail(r.Context(), digest)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		a.render(w, http.StatusBadRequest, page{View: "verify", Title: "Подтверждение почты", Error: "Ссылка недействительна или уже использована."})
		return
	}
	if err != nil {
		a.failure(w, "email_verification_failed")
		return
	}
	a.log.Info("email_verified", "request_id", w.Header().Get("X-Request-ID"))
	redirect(w, r, "/login?notice=verified")
}

func (a *app) loginForm(w http.ResponseWriter, r *http.Request) {
	data := page{View: "login", Title: "Вход"}
	switch r.URL.Query().Get("notice") {
	case "registered":
		data.Notice = "Если почта и ник доступны, мы отправили письмо. Проверьте ящик или войдите в свой аккаунт."
	case "verified":
		data.Notice = "Почта подтверждена. Войдите в аккаунт."
	}
	a.render(w, 200, data)
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	if !a.allow(w, r, "login_ip", a.ip(r), 30, 900) || !regularForm(w, r) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	password := r.PostForm.Get("password")
	data := page{View: "login", Title: "Вход", Error: "Неверный email или пароль."}
	if !validEmail(email) || !validText(password, 1, 128) {
		a.render(w, http.StatusUnauthorized, data)
		return
	}
	if !a.allow(w, r, "login_email", email, 5, 900) || !a.reserveWork(w) {
		return
	}
	defer func() { <-a.work }()
	id, salt, hash, err := a.store.loginCredentials(r.Context(), email)
	if errors.Is(err, pgx.ErrNoRows) {
		salt, hash = a.dummySalt, a.dummyHash
	} else if err != nil {
		a.failure(w, "login_lookup_failed")
		return
	}
	if !matchesPassword(password, salt, hash) || id == 0 {
		a.log.Info("login_denied", "request_id", w.Header().Get("X-Request-ID"))
		a.render(w, http.StatusUnauthorized, data)
		return
	}
	token, digest, err := newToken()
	if err != nil {
		a.failure(w, "session_token_failed")
		return
	}
	if err := a.store.resetRate(r.Context(), "login_email", email); err != nil {
		a.failure(w, "login_counter_reset_failed")
		return
	}
	if err := a.store.startSession(r.Context(), id, digest, a.sessionDigest(r)); err != nil {
		a.failure(w, "session_create_failed")
		return
	}
	a.cookie(w, token, 7*24*60*60)
	a.log.Info("login_succeeded", "request_id", w.Header().Get("X-Request-ID"), "user_id", id)
	redirect(w, r, "/me")
}

func (a *app) logout(w http.ResponseWriter, r *http.Request, viewer user) {
	if err := a.store.endSession(r.Context(), a.sessionDigest(r)); err != nil {
		a.failure(w, "logout_failed")
		return
	}
	a.cookie(w, "", -1)
	a.log.Info("logout", "request_id", w.Header().Get("X-Request-ID"), "user_id", viewer.ID)
	redirect(w, r, "/login")
}

func (a *app) home(w http.ResponseWriter, r *http.Request) {
	if a.sessionDigest(r) != nil {
		http.Redirect(w, r, "/feed", http.StatusSeeOther)
		return
	}
	a.render(w, 200, page{View: "home", Title: "Форум болельщиков"})
}

func (a *app) people(w http.ResponseWriter, r *http.Request, viewer user) {
	people, err := a.store.listProfiles(r.Context())
	if err != nil {
		a.failure(w, "profiles_read_failed")
		return
	}
	a.render(w, 200, page{View: "people", Title: "Болельщики", Viewer: viewer, People: people})
}

func (a *app) ownProfile(w http.ResponseWriter, r *http.Request, viewer user) {
	a.showProfile(w, r, viewer, viewer)
}

func (a *app) editProfileForm(w http.ResponseWriter, _ *http.Request, viewer user) {
	a.render(w, http.StatusOK, page{View: "edit-profile", Title: "Редактировать профиль", Viewer: viewer, Profile: viewer})
}

func (a *app) editProfile(w http.ResponseWriter, r *http.Request, viewer user) {
	if !parseForm(w, r, "multipart/form-data", registrationLimit) {
		return
	}
	defer r.MultipartForm.RemoveAll()
	profile := viewer
	profile.Name = strings.TrimSpace(r.PostForm.Get("name"))
	data := page{View: "edit-profile", Title: "Редактировать профиль", Viewer: viewer, Profile: profile}
	if !validText(profile.Name, 1, 80) {
		data.Error = "Имя должно содержать от 1 до 80 символов."
		a.render(w, http.StatusBadRequest, data)
		return
	}
	files := r.MultipartForm.File["avatar"]
	if len(files) > 0 {
		if !a.reserveWork(w) {
			return
		}
		defer func() { <-a.work }()
	}
	avatar, err := uploadedAvatar(files)
	if err != nil {
		data.Error = err.Error()
		a.render(w, http.StatusBadRequest, data)
		return
	}
	if err := a.store.updateProfile(r.Context(), viewer.ID, profile.Name, avatar); err != nil {
		a.failure(w, "profile_update_failed")
		return
	}
	redirect(w, r, "/me?notice=profile_updated")
}

func (a *app) profile(w http.ResponseWriter, r *http.Request, viewer user) {
	handle := r.PathValue("handle")
	if !handlePattern.MatchString(handle) {
		http.NotFound(w, r)
		return
	}
	profile, err := a.store.lookupProfile(r.Context(), handle)
	if a.checkLookup(w, r, err, "profile") {
		a.showProfile(w, r, viewer, profile)
	}
}

func (a *app) showProfile(w http.ResponseWriter, r *http.Request, viewer, profile user) {
	data := page{View: "profile", Title: profile.Name, Viewer: viewer, Profile: profile,
		Own: viewer.ID == profile.ID, Hidden: profile.Private && viewer.ID != profile.ID}
	if data.Own && r.URL.Query().Get("notice") == "resent" {
		data.Notice = "Если адрес ещё не подтверждён, мы отправили новое письмо."
	}
	if data.Own && r.URL.Query().Get("notice") == "profile_updated" {
		data.Notice = "Профиль обновлён."
	}
	if data.Own && r.URL.Query().Get("notice") == "post_deleted" {
		data.Notice = "Пост удалён."
	}
	if !data.Hidden {
		var before int64
		if value := r.URL.Query().Get("before"); value != "" {
			var err error
			before, err = strconv.ParseInt(value, 10, 64)
			if err != nil || before <= 0 {
				http.Error(w, "Некорректная страница", http.StatusBadRequest)
				return
			}
		}
		posts, err := a.store.profilePosts(r.Context(), viewer.ID, profile.ID, before)
		if err != nil {
			a.failure(w, "profile_posts_failed")
			return
		}
		if len(posts) > 25 {
			posts = posts[:25]
			data.Before = posts[len(posts)-1].ID
		}
		data.Posts = posts
		data.Cursor = before
	}
	a.render(w, 200, data)
}

func (a *app) avatar(full bool) func(http.ResponseWriter, *http.Request, user) {
	return func(w http.ResponseWriter, r *http.Request, _ user) {
		handle := r.PathValue("handle")
		if !handlePattern.MatchString(handle) {
			http.NotFound(w, r)
			return
		}
		img, err := a.store.avatar(r.Context(), handle, full)
		if !a.checkLookup(w, r, err, "avatar") {
			return
		}
		if img == nil {
			img, err = webFiles.ReadFile("web/default-avatar.png")
			if err != nil {
				a.failure(w, "default_avatar_read_failed")
				return
			}
			w.Header().Set("Content-Type", "image/png")
		} else {
			w.Header().Set("Content-Type", "image/jpeg")
		}
		w.Write(img)
	}
}

func (a *app) privacy(w http.ResponseWriter, r *http.Request, viewer user) {
	if !regularForm(w, r) {
		return
	}
	value := r.PostForm.Get("privacy")
	if value != "closed" && value != "open" {
		http.Error(w, "Некорректная настройка приватности", http.StatusBadRequest)
		return
	}
	private := value == "closed"
	if err := a.store.setPrivacy(r.Context(), viewer.ID, private); err != nil {
		a.failure(w, "privacy_update_failed")
		return
	}
	a.log.Info("privacy_changed", "request_id", w.Header().Get("X-Request-ID"), "user_id", viewer.ID, "private", private)
	redirect(w, r, "/me")
}

func (a *app) resend(w http.ResponseWriter, r *http.Request, viewer user) {
	if !a.allow(w, r, "resend_ip", a.ip(r), 30, 3600) ||
		!a.allow(w, r, "resend_email", viewer.Email, 3, 3600) {
		return
	}
	token, digest, err := newToken()
	if err != nil {
		a.failure(w, "verification_token_failed")
		return
	}
	issued, err := a.store.renewVerification(r.Context(), viewer.ID, digest)
	if err != nil {
		a.failure(w, "verification_renewal_failed")
		return
	}
	if issued {
		a.send(viewer.Email, token)
	}
	redirect(w, r, "/me?notice=resent")
}

func (a *app) publish(w http.ResponseWriter, r *http.Request, viewer user) {
	if !viewer.Verified {
		http.Error(w, "Сначала подтвердите почту", http.StatusForbidden)
		return
	}
	if !a.allow(w, r, "publish_user", strconv.FormatInt(viewer.ID, 10), 30, 3600) {
		return
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind == "multipart/form-data" {
		if !parseForm(w, r, kind, postUploadLimit) {
			return
		}
		defer r.MultipartForm.RemoveAll()
	} else if !regularForm(w, r) {
		return
	}
	body := strings.TrimSpace(r.PostForm.Get("body"))
	if !validText(body, 1, 5000) {
		http.Error(w, "Пост должен содержать от 1 до 5000 символов.", http.StatusBadRequest)
		return
	}
	tags, err := parsePostTags(r.PostForm.Get("tags"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	deadline, err := parsePostDeadline(r.PostForm.Get("deadline_local"), r.PostForm.Get("deadline_offset"), time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var image []byte
	if r.MultipartForm != nil {
		files := r.MultipartForm.File["image"]
		if len(files) > 1 {
			http.Error(w, "К посту можно прикрепить одно изображение.", http.StatusBadRequest)
			return
		}
		if len(files) == 1 {
			if !a.reserveWork(w) {
				return
			}
			defer func() { <-a.work }()
			file, err := files[0].Open()
			if err != nil {
				a.failure(w, "post_image_open_failed")
				return
			}
			defer file.Close()
			image, err = normalizeImage(file, postImageLimit, 12_000_000, 1920)
			if err != nil {
				http.Error(w, "Загрузите изображение JPEG или PNG до 5 МиБ и 12 мегапикселей.", http.StatusBadRequest)
				return
			}
		}
	}
	id, err := a.store.publish(r.Context(), viewer.ID, body, image, tags, deadline)
	if deadline != nil && errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "Дедлайн должен быть в будущем.", http.StatusBadRequest)
		return
	}
	if err != nil {
		a.failure(w, "post_publish_failed")
		return
	}
	redirect(w, r, "/posts/"+strconv.FormatInt(id, 10))
}

func (a *app) viewPost(w http.ResponseWriter, r *http.Request, viewer user) {
	id, ok := positiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	var cursor discussionCursor
	query := r.URL.Query()
	for _, field := range []struct {
		name string
		dest *int64
	}{{"through", &cursor.Through}, {"thread", &cursor.Thread}, {"reply_through", &cursor.ReplyThrough}} {
		if value := query.Get(field.name); value != "" {
			*field.dest, ok = positiveID(value)
			if ok {
				continue
			}
			http.Error(w, "Некорректная страница комментариев", http.StatusBadRequest)
			return
		}
	}
	post, author, discussion, err := a.store.viewPost(r.Context(), viewer.ID, id, cursor)
	if !a.checkLookup(w, r, err, "post") {
		return
	}
	data := page{View: "post", Title: "Публикация", Viewer: viewer, Profile: author, Post: post}
	if len(discussion) > discussionPageSize {
		data.OlderComments = discussion[discussionPageSize].Root.ID
		discussion = discussion[:discussionPageSize]
	}
	data.Discussion = discussion
	a.render(w, 200, data)
}

func (a *app) viewPostImage(w http.ResponseWriter, r *http.Request, viewer user) {
	id, ok := positiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	image, err := a.store.postImage(r.Context(), viewer.ID, id)
	if a.checkLookup(w, r, err, "post_image") {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(image)
	}
}

func positiveID(value string) (int64, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id > 0
}

func (a *app) likePost(w http.ResponseWriter, r *http.Request, viewer user) {
	id, ok := positiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !viewer.Verified {
		http.Error(w, "Сначала подтвердите почту", http.StatusForbidden)
		return
	}
	if !regularForm(w, r) || !a.allow(w, r, "like_user", strconv.FormatInt(viewer.ID, 10), 120, 600) {
		return
	}
	state := r.PostForm.Get("state")
	if state != "like" && state != "unlike" {
		http.Error(w, "Некорректное действие", http.StatusBadRequest)
		return
	}
	handle, err := a.store.setLike(r.Context(), viewer.ID, id, state == "like")
	if !a.checkLookup(w, r, err, "post_like") {
		return
	}
	idText := strconv.FormatInt(id, 10)
	destination := "/posts/" + idText
	if r.PostForm.Get("profile") == "1" {
		destination = "/profiles/" + handle
		if before, ok := positiveID(r.PostForm.Get("before")); ok {
			destination += "?before=" + strconv.FormatInt(before, 10)
		}
		destination += "#post-" + idText
	}
	redirect(w, r, destination)
}

func (a *app) commentOnPost(w http.ResponseWriter, r *http.Request, viewer user) {
	id, ok := positiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !viewer.Verified {
		http.Error(w, "Сначала подтвердите почту", http.StatusForbidden)
		return
	}
	if !regularForm(w, r) || !a.allow(w, r, "comment_user", strconv.FormatInt(viewer.ID, 10), 30, 3600) {
		return
	}
	var parentID *int64
	if value := r.PostForm.Get("parent_id"); value != "" {
		parent, ok := positiveID(value)
		if !ok {
			http.Error(w, "Некорректный комментарий для ответа", http.StatusBadRequest)
			return
		}
		parentID = &parent
	}
	body := strings.TrimSpace(r.PostForm.Get("body"))
	if !validText(body, 1, 2000) {
		http.Error(w, "Комментарий должен содержать от 1 до 2000 символов.", http.StatusBadRequest)
		return
	}
	commentID, threadID, err := a.store.addComment(r.Context(), viewer.ID, id, parentID, body)
	if a.checkLookup(w, r, err, "post_comment") {
		destination := "/posts/" + strconv.FormatInt(id, 10)
		if parentID != nil {
			thread := strconv.FormatInt(threadID, 10)
			destination += "?through=" + thread + "&thread=" + thread
		}
		redirect(w, r, destination+"#comment-"+strconv.FormatInt(commentID, 10))
	}
}

func (a *app) checkLookup(w http.ResponseWriter, r *http.Request, err error, resource string) bool {
	if errors.Is(err, pgx.ErrNoRows) {
		a.log.Info("resource_unavailable", "request_id", w.Header().Get("X-Request-ID"), "resource", resource)
		http.NotFound(w, r)
		return false
	}
	if err != nil {
		a.failure(w, resource+"_read_failed")
		return false
	}
	return true
}
