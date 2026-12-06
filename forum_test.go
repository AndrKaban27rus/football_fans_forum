package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestTokenAndAvatar(t *testing.T) {
	first, digest, err := newToken()
	if err != nil || len(first) != 43 || !bytes.Equal(tokenDigest(first), digest) {
		t.Fatal("invalid 32-byte token or digest")
	}
	second, _, err := newToken()
	if err != nil || second == first || tokenDigest(first+"=") != nil {
		t.Fatal("tokens must be unique and use canonical unpadded encoding")
	}
	img, err := normalizeAvatar(bytes.NewReader(testPNG(t)))
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(img.Thumbnail))
	if err != nil || format != "jpeg" || cfg.Width != 512 || cfg.Height != 256 {
		t.Fatalf("unexpected normalized avatar: %+v %s %v", cfg, format, err)
	}
	cfg, format, err = image.DecodeConfig(bytes.NewReader(img.Full))
	if err != nil || format != "jpeg" || cfg.Width != 640 || cfg.Height != 320 {
		t.Fatalf("unexpected full avatar: %+v %s %v", cfg, format, err)
	}
	if _, err := normalizeAvatar(strings.NewReader("<svg></svg>")); err == nil {
		t.Fatal("unsupported file accepted")
	}
}

func TestReplyWord(t *testing.T) {
	for count, want := range map[int64]string{1: "ответ", 2: "ответа", 5: "ответов", 11: "ответов", 14: "ответов", 21: "ответ", 24: "ответа"} {
		if got := replyWord(count); got != want {
			t.Errorf("%d: got %q, want %q", count, got, want)
		}
	}
}

func TestPostDeadlineOffsets(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, sample := range []struct {
		local, offset, utc string
	}{
		{"2026-12-04T18:30", "180", "2026-12-04T15:30:00Z"},
		{"2026-12-04T10:30", "-300", "2026-12-04T15:30:00Z"},
		{"2026-12-04T21:15", "345", "2026-12-04T15:30:00Z"},
	} {
		deadline, err := parsePostDeadline(sample.local, sample.offset, now)
		if err != nil || deadline.Format(time.RFC3339) != sample.utc {
			t.Errorf("%s offset %s: got %v, %v", sample.local, sample.offset, deadline, err)
		}
	}
	if deadline, err := parsePostDeadline("", "", now); deadline != nil || err != nil {
		t.Fatal("omitting the deadline failed")
	}
	for _, sample := range []struct{ local, offset string }{
		{"2026-12-04T12:00", "0"}, {"2026-12-04T20:00", ""},
		{"2026-02-31T12:00", "0"}, {"2026-12-04T20:00", "841"},
	} {
		if _, err := parsePostDeadline(sample.local, sample.offset, now); err == nil {
			t.Errorf("accepted deadline %q at offset %q", sample.local, sample.offset)
		}
	}
}

func TestPostTags(t *testing.T) {
	tags, err := parsePostTags(" #Zenit  #ЗЕНИТ\t#разбор_матча #РПЛ_2026 #Cafe\u0301 ")
	if err != nil || len(tags) != 4 {
		t.Fatalf("unexpected normalized tags: %+v, %v", tags, err)
	}
	if tags[0] != (postTag{Label: "#Zenit", Key: "зенит"}) ||
		tags[1].Key != "разбор_матча" || tags[2].Key != "рпл_2026" ||
		tags[3] != (postTag{Label: "#Café", Key: "café"}) {
		t.Fatalf("unexpected display labels and filter keys: %+v", tags)
	}
	for _, invalid := range []string{"", "#", "зенит", "#зенит футбол", "#a-b", "#_",
		"#" + strings.Repeat("а", 33), "#1 #2 #3 #4 #5 #6 #7 #8 #9"} {
		if _, err := parsePostTags(invalid); err == nil {
			t.Errorf("accepted invalid tags: %q", invalid)
		}
	}
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 640, 320))); err != nil {
		t.Fatal(err)
	}
	return img.Bytes()
}

func TestForumLifecycle(t *testing.T) {
	if os.Getenv("FORUM_INTEGRATION_TEST") != "1" {
		t.Skip("set FORUM_INTEGRATION_TEST=1 with a migrated test database")
	}
	ctx := t.Context()
	secret, err := loadSecretSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openDatabase(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const origin = "https://forum.example.test"
	const ownerPassword = "test8xyz"
	const otherPassword = "a strong test passphrase."
	var messages = make(map[string]string)
	var logs bytes.Buffer
	s := store{db}
	if err := s.checkRuntimeRole(ctx); err != nil {
		t.Fatal(err)
	}
	a := newApp(settings{origin: origin}, s, slog.New(slog.NewJSONHandler(&logs, nil)), func(address, token string) {
		messages[address] = token
	})
	handler := a.routes()
	distinct, _, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	suffix := strings.ToLower(strings.ReplaceAll(distinct[:12], "-", "_"))
	owner, other := "a_"+suffix, "b_"+suffix
	ownerEmail, otherEmail := owner+"@example.test", other+"@example.test"
	tail := sha256.Sum256([]byte(distinct))
	ip := "[2001:db8::" + hex.EncodeToString(tail[:2]) + ":" + hex.EncodeToString(tail[2:4]) + "]"

	request := func(method, path, contentType, body string, cookie *http.Cookie, from string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		r.RemoteAddr = ip + ":12345"
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		if from != "" {
			r.Header.Set("Origin", from)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	get := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return request(http.MethodGet, path, "", "", cookie, "")
	}
	form := func(path string, values url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		return request(http.MethodPost, path, "application/x-www-form-urlencoded", values.Encode(), cookie, origin)
	}
	register := func(handle, email, password string, withAvatar bool) *httptest.ResponseRecorder {
		var payload bytes.Buffer
		form := multipart.NewWriter(&payload)
		for key, value := range map[string]string{
			"name": "Example " + handle, "handle": "@" + handle, "email": email,
			"password": password, "password_repeat": password,
		} {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		filename := ""
		if withAvatar {
			filename = "ignored.png"
		}
		file, err := form.CreateFormFile("avatar", filename)
		if err != nil {
			t.Fatal(err)
		}
		if withAvatar {
			if _, err := file.Write(testPNG(t)); err != nil {
				t.Fatal(err)
			}
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return request(http.MethodPost, "/register", form.FormDataContentType(), payload.String(), nil, origin)
	}
	expect := func(w *httptest.ResponseRecorder, status int, contains string) {
		t.Helper()
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("expected %d, body containing %q, got %d: %.500s", status, contains, w.Code, w.Body.String())
		}
	}
	login := func(email, password string) *http.Cookie {
		result := form("/login", url.Values{"email": {email}, "password": {password}}, nil)
		expect(result, http.StatusSeeOther, "")
		cookies := result.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatal("expected one session cookie")
		}
		cookie := cookies[0]
		if cookie.Name != "__Host-session" || !cookie.Secure || !cookie.HttpOnly ||
			cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" || tokenDigest(cookie.Value) == nil {
			t.Fatalf("unexpected session cookie attributes")
		}
		return cookie
	}

	expect(get("/", nil), 200, "Форум болельщиков")
	registration := get("/register", nil)
	expect(registration, 200, "От 8 до 25 символов")
	if registration.Header().Get("Referrer-Policy") != "strict-origin" {
		t.Fatal("form referrer policy must preserve same-origin POSTs and omit URL paths")
	}
	expect(register(owner, ownerEmail, "test7xy", false), http.StatusBadRequest, "от 8 до 25 символов")
	expect(register(owner, ownerEmail, otherPassword+"x", false), http.StatusBadRequest, "от 8 до 25 символов")
	expect(register(owner, ownerEmail, ownerPassword, false), http.StatusSeeOther, "")
	expect(register(other, otherEmail, otherPassword, true), http.StatusSeeOther, "")
	expect(register(owner+"_x", ownerEmail, ownerPassword, false), http.StatusSeeOther, "")
	if len(messages) != 2 || messages[ownerEmail] == "" || messages[otherEmail] == "" {
		t.Fatal("expected mail only for successful registrations")
	}
	wrong := url.Values{"email": {ownerEmail}, "password": {"incorrect test password"}}
	failedKnown := form("/login", wrong, nil)
	wrong.Set("email", "unknown_"+suffix+"@example.test")
	failedUnknown := form("/login", wrong, nil)
	expect(failedKnown, http.StatusUnauthorized, "Неверный email или пароль.")
	if failedKnown.Code != failedUnknown.Code || failedKnown.Body.String() != failedUnknown.Body.String() {
		t.Fatal("login responses allow email enumeration")
	}
	ownerCookie := login(ownerEmail, ownerPassword)
	otherCookie := login(otherEmail, otherPassword)
	postValues := url.Values{"body": {"<script>private match analysis</script>"}}
	expect(form("/posts", postValues, ownerCookie), http.StatusForbidden, "подтвердите почту")
	token := messages[ownerEmail]
	expect(get("/verify?token="+url.QueryEscape(token), nil), 200, "Подтвердить адрес")
	expect(form("/posts", postValues, ownerCookie), http.StatusForbidden, "подтвердите почту")
	expect(form("/verify", url.Values{"token": {token}}, nil), http.StatusSeeOther, "")
	expect(form("/verify", url.Values{"token": {token}}, nil), http.StatusBadRequest, "уже использована")
	ownPage := get("/me", ownerCookie)
	expect(ownPage, 200, "✅")
	if strings.Contains(ownPage.Body.String(), ownerEmail) {
		t.Fatal("email is displayed on the owner's profile page")
	}
	defaultAvatar := get("/profiles/"+owner+"/avatar", otherCookie)
	if defaultAvatar.Code != 200 || defaultAvatar.Header().Get("Content-Type") != "image/png" {
		t.Fatal("default avatar is unavailable")
	}
	if _, format, err := image.DecodeConfig(defaultAvatar.Body); err != nil || format != "png" {
		t.Fatal("default avatar is not a valid PNG")
	}
	avatar := get("/profiles/"+other+"/avatar", ownerCookie)
	if avatar.Code != 200 || avatar.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatal("avatar is unavailable")
	}
	expect(get("/me/edit", nil), http.StatusSeeOther, "")
	expect(get("/me/edit", ownerCookie), 200, "@"+owner)
	editProfile := func(name string, photo []byte, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		var payload bytes.Buffer
		form := multipart.NewWriter(&payload)
		if err := form.WriteField("name", name); err != nil {
			t.Fatal(err)
		}
		if err := form.WriteField("handle", other); err != nil {
			t.Fatal(err)
		}
		if photo != nil {
			file, err := form.CreateFormFile("avatar", "new-avatar.png")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(photo); err != nil {
				t.Fatal(err)
			}
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		return request(http.MethodPost, "/me/edit", form.FormDataContentType(), payload.String(), cookie, origin)
	}
	expect(editProfile("Новое имя", nil, nil), http.StatusUnauthorized, "")
	expect(editProfile(" ", nil, ownerCookie), http.StatusBadRequest, "от 1 до 80 символов")
	expect(editProfile("Новое имя", []byte("not an image"), ownerCookie), http.StatusBadRequest, "JPEG или PNG")
	expect(editProfile("Новое имя", nil, ownerCookie), http.StatusSeeOther, "")
	ownerAvatar := "/profiles/" + owner + "/avatar"
	if got := get(ownerAvatar, otherCookie).Header().Get("Content-Type"); got != "image/png" {
		t.Fatal("name-only edit replaced the default avatar")
	}
	expect(editProfile("Новое имя болельщика", testPNG(t), ownerCookie), http.StatusSeeOther, "")
	publicProfile := get("/profiles/"+owner, otherCookie)
	expect(publicProfile, 200, "Новое имя болельщика")
	expect(publicProfile, 200, "@"+owner)
	expect(publicProfile, 200, `data-avatar-open href="`+ownerAvatar+`/full"`)
	expect(get("/profiles/"+other, ownerCookie), 200, "Example "+other)
	full := get(ownerAvatar+"/full", otherCookie)
	expect(full, 200, "")
	cfg, format, err := image.DecodeConfig(full.Body)
	if err != nil || format != "jpeg" || cfg.Width != 640 || cfg.Height != 320 {
		t.Fatalf("full avatar endpoint returned %+v %s %v", cfg, format, err)
	}
	expect(get(ownerAvatar+"/full", nil), http.StatusSeeOther, "")
	expect(editProfile("Имя после смены фото", nil, ownerCookie), http.StatusSeeOther, "")
	full = get(ownerAvatar+"/full", otherCookie)
	cfg, _, err = image.DecodeConfig(full.Body)
	if err != nil || cfg.Width != 640 || cfg.Height != 320 {
		t.Fatalf("name-only edit lost the full avatar: %+v %v", cfg, err)
	}
	expect(get("/feed", ownerCookie), 200, "<h1>Лента</h1>")
	var upload bytes.Buffer
	writer := multipart.NewWriter(&upload)
	if err := writer.WriteField("body", postValues.Get("body")); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("tags", "#Zenit #Разбор_матча"); err != nil {
		t.Fatal(err)
	}
	file, err := writer.CreateFormFile("image", "match.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(testPNG(t)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	published := request(http.MethodPost, "/posts", writer.FormDataContentType(), upload.String(), ownerCookie, origin)
	expect(published, http.StatusSeeOther, "")
	postPath := published.Header().Get("Location")
	postID, err := strconv.ParseInt(strings.TrimPrefix(postPath, "/posts/"), 10, 64)
	if err != nil {
		t.Fatal("post route missing")
	}
	expect(get(postPath, otherCookie), 200, "&lt;script&gt;private match analysis")
	expect(get("/profiles/"+owner, otherCookie), 200, postPath+"/image")
	expect(get(postPath, otherCookie), 200, postPath+"/image")
	postImage := get(postPath+"/image", otherCookie)
	if postImage.Code != 200 || postImage.Header().Get("Content-Type") != "image/jpeg" ||
		postImage.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("post image is unavailable or uses unsafe caching")
	}
	if _, format, err := image.DecodeConfig(postImage.Body); err != nil || format != "jpeg" {
		t.Fatal("post image was not normalized to JPEG")
	}
	expect(get(postPath, nil), http.StatusSeeOther, "")
	likePath, commentPath := postPath+"/like", postPath+"/comments"
	like := url.Values{"state": {"like"}}
	unlike := url.Values{"state": {"unlike"}}
	commentValues := url.Values{"body": {"<b>первая реплика</b>"}}
	expect(form(likePath, like, otherCookie), http.StatusForbidden, "подтвердите почту")
	expect(form(commentPath, commentValues, otherCookie), http.StatusForbidden, "подтвердите почту")
	expect(form("/verify", url.Values{"token": {messages[otherEmail]}}, nil), http.StatusSeeOther, "")
	expect(form(likePath, like, otherCookie), http.StatusSeeOther, "")
	expect(form(likePath, like, otherCookie), http.StatusSeeOther, "")
	expect(get("/profiles/"+owner, otherCookie), 200, `aria-pressed="true"`)
	expect(form(likePath, unlike, otherCookie), http.StatusSeeOther, "")
	expect(form(likePath, unlike, otherCookie), http.StatusSeeOther, "")
	expect(get(postPath, otherCookie), 200, `aria-pressed="false"`)
	expect(form(likePath, like, otherCookie), http.StatusSeeOther, "")
	parent := form(commentPath, commentValues, otherCookie)
	expect(parent, http.StatusSeeOther, "")
	_, parentID, ok := strings.Cut(parent.Header().Get("Location"), "#comment-")
	if !ok {
		t.Fatal("redirect to the new comment is missing")
	}
	reply := url.Values{"body": {"Ответ автора"}, "parent_id": {parentID}}
	topReply := form(commentPath, reply, ownerCookie)
	expect(topReply, http.StatusSeeOther, "")
	_, replyID, ok := strings.Cut(topReply.Header().Get("Location"), "#comment-")
	if !ok || !strings.Contains(topReply.Header().Get("Location"), "thread="+parentID) {
		t.Fatal("reply should reopen its original thread")
	}
	nested := url.Values{"body": {"Дальше по теме"}, "parent_id": {replyID}}
	expect(form(commentPath, nested, otherCookie), http.StatusSeeOther, "")
	nested.Set("body", "Ещё один ответ")
	expect(form(commentPath, nested, otherCookie), http.StatusSeeOther, "")
	expect(request(http.MethodPost, commentPath, writer.FormDataContentType(), upload.String(), ownerCookie, origin),
		http.StatusUnsupportedMediaType, "")
	postPage := get(postPath, otherCookie)
	expect(postPage, 200, "Ответ автора")
	expect(postPage, 200, "&lt;b&gt;первая реплика&lt;/b&gt;")
	expect(postPage, 200, "Смотреть 3 ответа")
	expect(postPage, 200, "@"+other+"</a> Ответ автора")
	expect(postPage, 200, "@"+owner+"</a> Дальше по теме")
	if strings.Count(postPage.Body.String(), "data-replies") != 1 || strings.Contains(postPage.Body.String(), "В ответ @") {
		t.Fatal("answers must share a single disclosure under the root comment")
	}
	expect(get(postPath+"?thread="+parentID, otherCookie), 200, "data-replies open")
	expect(postPage, 200, "<time datetime=")
	expect(get(postPath+"?through=9223372036854775807", otherCookie), 200, "Ответ автора")
	expect(get("/profiles/"+owner+"?before=9223372036854775807", otherCookie), 200, "private match analysis")
	expect(get("/static/forum.js", nil), 200, "Intl.DateTimeFormat")
	expect(form("/posts", url.Values{"body": {"Post without tags"}}, ownerCookie), http.StatusBadRequest, "от 1 до 8 тегов")
	expect(form("/posts", url.Values{"body": {"Invalid post"}, "tags": {"#зенит футбол"}}, ownerCookie),
		http.StatusBadRequest, "от 1 до 8 тегов")
	another := form("/posts", url.Values{"body": {"Another post"}, "tags": {"#зенит"}}, ownerCookie)
	expect(another, http.StatusSeeOther, "")
	expect(get(another.Header().Get("Location")+"/image", otherCookie), http.StatusNotFound, "")
	expect(form(another.Header().Get("Location")+"/comments", reply, ownerCookie), http.StatusNotFound, "")

	likedViewer, err := s.lookupProfile(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	expect(get("/feed", nil), http.StatusSeeOther, "")
	expect(get("/feed?before=invalid", otherCookie), http.StatusBadRequest, "")
	fresh := get("/feed?tag=Zenit", otherCookie)
	expect(fresh, http.StatusOK, "data-feed-view=")
	expect(fresh, http.StatusOK, "#Zenit")
	expect(fresh, http.StatusOK, "#зенит")
	if strings.Index(fresh.Body.String(), "Another post") >= strings.Index(fresh.Body.String(), "private match analysis") {
		t.Fatal("fresh posts are not ordered newest first")
	}
	older := get("/feed?tag="+url.QueryEscape("#зенит")+"&before="+
		url.QueryEscape("2099-01-01T00:00:00Z,9223372036854775807"), otherCookie)
	expect(older, http.StatusOK, "private match analysis")
	viewCount := func(want int) {
		t.Helper()
		var got int
		err := s.asViewer(ctx, likedViewer.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT count(*) FROM post_impressions WHERE post_id = $1", postID).Scan(&got)
		})
		if err != nil || got != want {
			t.Fatalf("impression count %d (want %d): %v", got, want, err)
		}
	}
	viewCount(0)
	view := url.Values{"post_id": {strconv.FormatInt(postID, 10)}, "view_id": {"ABCDEFGHIJKLMNOPQRSTUVWXYZ"}}
	expect(form("/feed/impressions", view, nil), http.StatusUnauthorized, "")
	expect(form("/feed/impressions", view, otherCookie), http.StatusNoContent, "")
	expect(form("/feed/impressions", view, otherCookie), http.StatusNoContent, "")
	viewCount(1)
	interaction, _, discussion, err := s.viewPost(ctx, likedViewer.ID, postID, discussionCursor{})
	if err != nil || interaction.Likes != 1 || interaction.Comments != 4 || !interaction.Liked ||
		!interaction.HasImage || len(discussion) != 1 || len(discussion[0].Replies) != 3 {
		t.Fatalf("unexpected post interaction totals: %+v, %d comments, %v", interaction, len(discussion), err)
	}
	privacy := url.Values{"privacy": {"closed"}, "user_id": {"999999"}}
	expect(request(http.MethodPost, "/me/privacy", "application/x-www-form-urlencoded", privacy.Encode(), ownerCookie,
		"https://untrusted.example.test"), http.StatusForbidden, "")
	expect(get(postPath, otherCookie), 200, "private match analysis")
	expect(form("/me/privacy", privacy, ownerCookie), http.StatusSeeOther, "")
	closedFeed := get("/feed?tag=Zenit", otherCookie)
	expect(closedFeed, http.StatusOK, "")
	if strings.Contains(closedFeed.Body.String(), "private match analysis") {
		t.Fatal("closed post is visible in the feed")
	}
	view.Set("view_id", "ZBCDEFGHIJKLMNOPQRSTUVWXYZ")
	expect(form("/feed/impressions", view, otherCookie), http.StatusNoContent, "")
	closed := get("/profiles/"+owner, otherCookie)
	expect(closed, 200, "Посты видны только владельцу")
	if strings.Contains(closed.Body.String(), ownerEmail) || strings.Contains(closed.Body.String(), "private match analysis") {
		t.Fatal("closed profile exposes private data")
	}
	missing := get(postPath, otherCookie)
	expect(missing, http.StatusNotFound, "")
	expect(get(postPath+"/image", otherCookie), http.StatusNotFound, "")
	expect(get(postPath+"/image", ownerCookie), 200, "")
	expect(form(likePath, unlike, otherCookie), http.StatusNotFound, "")
	expect(form(commentPath, commentValues, otherCookie), http.StatusNotFound, "")
	if missing.Body.String() != get("/posts/9223372036854775807", otherCookie).Body.String() ||
		missing.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("hidden post response differs from an absent post or permits caching")
	}
	expect(get(postPath, ownerCookie), 200, "private match analysis")

	viewer := likedViewer
	author, err := s.lookupProfile(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	var rls, unsafeRole bool
	err = db.QueryRow(ctx, `SELECT row_security_active('posts'),
		(SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)`).Scan(&rls, &unsafeRole)
	if err != nil || !rls || unsafeRole {
		t.Fatalf("runtime role does not enforce RLS: %v", err)
	}
	var count int
	err = s.asViewer(ctx, viewer.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM posts WHERE id = $1)
			+ (SELECT count(*) FROM post_likes WHERE post_id = $1)
			+ (SELECT count(*) FROM comments WHERE post_id = $1)`, postID).Scan(&count)
	})
	if err != nil || count != 0 {
		t.Fatalf("RLS exposed a private post or its interactions: %d %v", count, err)
	}
	err = s.asViewer(ctx, viewer.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO posts (author_id, body, tags, tag_keys)
			VALUES ($1, 'forged', ARRAY['#football'], ARRAY['football'])`, author.ID)
		return err
	})
	if err == nil {
		t.Fatal("RLS accepted publication for another user")
	}
	expect(form("/me/privacy", url.Values{"privacy": {"open"}}, ownerCookie), http.StatusSeeOther, "")
	viewCount(1)
	expect(get(postPath, otherCookie), 200, "private match analysis")
	expect(get(postPath, ownerCookie), 200, "Удалить пост")
	if strings.Contains(get(postPath, otherCookie).Body.String(), "Удалить пост") {
		t.Fatal("another user is offered post deletion")
	}
	expect(form(postPath+"/delete", nil, otherCookie), http.StatusNotFound, "")
	expect(form(commentPath+"/"+parentID+"/delete", nil, ownerCookie), http.StatusNotFound, "")
	expect(form(commentPath+"/"+replyID+"/delete", nil, otherCookie), http.StatusNotFound, "")
	expect(form(commentPath+"/"+parentID+"/delete", nil, otherCookie), http.StatusSeeOther, "")
	afterDeletion := get(postPath, ownerCookie)
	expect(afterDeletion, 200, "Комментарий удалён.")
	expect(afterDeletion, 200, "Ответ автора")
	if strings.Contains(afterDeletion.Body.String(), "первая реплика") {
		t.Fatal("deleted comment text is still exposed")
	}
	expect(form(commentPath, reply, ownerCookie), http.StatusNotFound, "")
	expect(form(commentPath+"/"+replyID+"/delete", nil, ownerCookie), http.StatusSeeOther, "")
	expect(get(postPath, otherCookie), 200, "Дальше по теме")
	afterPost, _, _, err := s.viewPost(ctx, likedViewer.ID, postID, discussionCursor{})
	if err != nil || afterPost.Comments != 2 {
		t.Fatalf("expected two surviving replies: %+v %v", afterPost, err)
	}

	future := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
	expiringValues := url.Values{
		"body": {"Meet before kickoff"}, "tags": {"#встреча"},
		"deadline_local": {future.Add(3 * time.Hour).Format("2006-01-02T15:04")}, "deadline_offset": {"180"},
	}
	futurePost := form("/posts", expiringValues, ownerCookie)
	expect(futurePost, http.StatusSeeOther, "")
	expect(get(futurePost.Header().Get("Location"), ownerCookie), 200,
		`data-expiry datetime="`+future.Format(time.RFC3339)+`"`)
	expiringValues.Set("deadline_local", "2000-01-01T14:00")
	expect(form("/posts", expiringValues, ownerCookie), http.StatusBadRequest, "Дедлайн должен быть в будущем")
	otherPostPath := another.Header().Get("Location")
	expect(form(otherPostPath+"/comments", url.Values{"body": {"Discussion of a removed post"}}, otherCookie),
		http.StatusSeeOther, "")
	expect(form(otherPostPath+"/delete", nil, ownerCookie), http.StatusSeeOther, "")
	expect(get(otherPostPath, ownerCookie), http.StatusNotFound, "")

	var expiredID int64
	err = s.asViewer(ctx, author.ID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT nextval('posts_id_seq')").Scan(&expiredID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO posts (id, author_id, body, tags, tag_keys, image, deadline_at)
			OVERRIDING SYSTEM VALUE VALUES ($1, $2, 'Past meetup', ARRAY['#встреча'], ARRAY['встреча'],
			$3, statement_timestamp() - interval '1 minute')`, expiredID, author.ID, []byte{1})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	expiredPath := "/posts/" + strconv.FormatInt(expiredID, 10)
	expect(get(expiredPath, ownerCookie), http.StatusNotFound, "")
	expect(get(expiredPath+"/image", otherCookie), http.StatusNotFound, "")
	expect(form(expiredPath+"/comments", commentValues, otherCookie), http.StatusNotFound, "")
	if strings.Contains(get("/feed", ownerCookie).Body.String(), "Past meetup") {
		t.Fatal("expired post is visible in the author's feed")
	}
	var purged int
	if err := db.QueryRow(ctx, "SELECT public.purge_expired_posts()").Scan(&purged); err != nil || purged != 1 {
		t.Fatalf("expired post was not physically removed: %d %v", purged, err)
	}
	expect(get(futurePost.Header().Get("Location"), ownerCookie), 200, "Meet before kickoff")
	var unscoped int64
	err = db.QueryRow(ctx, "SELECT id FROM posts WHERE id = $1", postID).Scan(&unscoped)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("post readable outside viewer transaction: %v", err)
	}
	expect(form("/logout", nil, ownerCookie), http.StatusSeeOther, "")
	expect(get("/me", ownerCookie), http.StatusSeeOther, "")
	for range 4 {
		expect(form("/login", wrong, nil), http.StatusUnauthorized, "Неверный email или пароль.")
	}
	expect(form("/login", wrong, nil), http.StatusTooManyRequests, "Слишком много попыток")
	if strings.Contains(logs.String(), token) || strings.Contains(logs.String(), ownerCookie.Value) ||
		strings.Contains(logs.String(), ownerEmail) || strings.Contains(logs.String(), ownerPassword) ||
		strings.Contains(logs.String(), otherPassword) {
		t.Fatal("logs contain authentication material or email")
	}
}
