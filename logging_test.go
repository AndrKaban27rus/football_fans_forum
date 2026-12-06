package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDailyLogRolloverAndSharedAppend(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	loc, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 20, 59, 59, 0, time.UTC)
	newOutput := func() *dailyLog {
		return &dailyLog{root: root, location: loc, now: func() time.Time { return now }, console: io.Discard, fallback: io.Discard}
	}
	frontend := newOutput()
	backend := newOutput()
	t.Cleanup(func() { frontend.Close(); backend.Close() })
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("log directory should be lazy: %v", err)
	}
	slog.New(slog.NewJSONHandler(frontend, nil)).Info("first")
	now = now.Add(time.Second)
	var workers sync.WaitGroup
	for _, writer := range []*dailyLog{frontend, backend} {
		workers.Go(func() {
			log := slog.New(slog.NewJSONHandler(writer, nil))
			for range 25 {
				log.Info("second day")
			}
		})
	}
	workers.Wait()
	for date, total := range map[string]int{"06.12.2026": 1, "07.12.2026": 50} {
		data, err := os.ReadFile(filepath.Join(root, date, "app.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
		if len(lines) != total {
			t.Fatalf("%s: got %d log records, want %d", date, len(lines), total)
		}
		for _, line := range lines {
			if !json.Valid(line) {
				t.Fatalf("invalid JSON in %s", date)
			}
		}
	}
}

func TestDailyLogFailureLeavesConsoleAvailable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	if err := os.WriteFile(root, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var console, fallback bytes.Buffer
	writer := &dailyLog{root: root, location: time.UTC, now: time.Now, console: &console, fallback: &fallback}
	log := slog.New(slog.NewJSONHandler(writer, nil))
	log.Error("first")
	log.Info("second")
	if !strings.Contains(console.String(), "first") || !strings.Contains(console.String(), "second") ||
		strings.Count(fallback.String(), "could not write") != 1 {
		t.Fatal("file failure should be reported once while stdout remains available")
	}
}

func TestHTTPLogAllowlist(t *testing.T) {
	var records bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&records, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /posts/{id}/like", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		setRequestUser(r.Context(), 5)
		w.WriteHeader(http.StatusBadRequest)
	})
	mux.HandleFunc("GET /feed", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := logRequests(log, mux)
	req := httptest.NewRequest(http.MethodPost, "/posts/12/like?before=34&token=query-secret",
		strings.NewReader("state=like&password=form-secret&email=private%40example.test&body=private-text&view_id=private-view"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("Authorization", "Bearer header-secret")
	req.Header.Set("Cookie", "forum-dev-session=cookie-secret")
	req.Header.Set("Referer", "http://localhost:8080/verify?token=referer-secret")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/feed?tag=Zenit", nil))

	for _, expected := range []string{
		`"level":"WARN"`, `"route":"POST /posts/{id}/like"`, `"user_id":5`, `"post_id":12`, `"before":34`,
		`"state":"like"`, `"content_type":"application/x-www-form-urlencoded"`, `"tag":"#Zenit"`,
	} {
		if !strings.Contains(records.String(), expected) {
			t.Errorf("missing %s", expected)
		}
	}
	for _, secret := range []string{
		"query-secret", "form-secret", "private@example.test", "private-text", "private-view",
		"header-secret", "cookie-secret", "referer-secret", "charset",
	} {
		if strings.Contains(records.String(), secret) {
			t.Errorf("log exposed %s", secret)
		}
	}
}
