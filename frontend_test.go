package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAPIOrigin(t *testing.T) {
	const origin = "http://localhost:8080"
	calls := 0
	api := apiCORS(origin, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, test := range []struct {
		name, method, origin, preflightMethod, headers string
		status, calls                                  int
	}{
		{"allowed read", "GET", origin, "", "", 204, 1},
		{"allowed write", "POST", origin, "", "", 204, 1},
		{"allowed preflight", "OPTIONS", origin, "POST", "Content-Type", 204, 0},
		{"foreign preflight", "OPTIONS", "http://localhost:8082", "POST", "Content-Type", 403, 0},
		{"other port", "POST", "http://localhost:8082", "", "", 403, 0},
		{"host prefix", "GET", "http://localhost.example:8080", "", "", 403, 0},
		{"opaque", "POST", "null", "", "", 403, 0},
		{"missing", "GET", "", "", "", 403, 0},
		{"extra header", "OPTIONS", origin, "POST", "X-Unknown", 403, 0},
		{"extra method", "OPTIONS", origin, "DELETE", "", 403, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(test.method, "http://localhost:8081/me", nil)
			if test.origin != "" {
				r.Header.Set("Origin", test.origin)
			}
			r.Header.Set("Access-Control-Request-Method", test.preflightMethod)
			if test.headers != "" {
				r.Header.Set("Access-Control-Request-Headers", test.headers)
			}
			w := httptest.NewRecorder()
			before := calls
			api.ServeHTTP(w, r)
			if w.Code != test.status || calls-before != test.calls {
				t.Fatalf("got status %d and %d handler calls", w.Code, calls-before)
			}
			if !strings.Contains(strings.Join(w.Header().Values("Vary"), " "), "Origin") {
				t.Fatal("response does not vary by origin")
			}
			if test.status == 204 {
				if w.Header().Get("Access-Control-Allow-Origin") != origin ||
					w.Header().Get("Access-Control-Allow-Credentials") != "true" {
					t.Fatal("exact credentialed origin missing")
				}
			} else if w.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatal("denied origin received CORS permission")
			}
		})
	}
}

func TestFrontendProxy(t *testing.T) {
	const frontendURL = "http://localhost:8080"
	api := apiCORS(frontendURL, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "forum-dev-session=test-token" {
			http.Error(w, "missing session", http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Forum-Page", "1")
		w.Header().Set("X-Request-ID", "test-backend-request")
		writeJSON(w, http.StatusOK, page{Title: "Лента", View: "feed", Viewer: user{ID: 1}})
	}))
	origin, _ := url.Parse(frontendURL)
	backend, _ := url.Parse("http://app:8080")
	var accessLog strings.Builder
	log := slog.New(slog.NewJSONHandler(&accessLog, nil))
	cfg := frontendConfig{origin: origin, backend: backend, browserAPI: "http://localhost:8081", development: true}
	handler := cfg.routes(log, handlerTransport{handler: api})
	r := httptest.NewRequest(http.MethodGet, frontendURL+"/feed", nil)
	r.AddCookie(&http.Cookie{Name: "forum-dev-session", Value: "test-token"})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<h1>Лента</h1>") ||
		!strings.Contains(w.Body.String(), `data-browser-api="http://localhost:8081"`) {
		t.Fatalf("frontend did not render backend data: status %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "" ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "connect-src 'self' http://localhost:8081") {
		t.Fatal("frontend has incorrect response headers")
	}
	if ids := w.Header().Values("X-Request-ID"); len(ids) != 1 || ids[0] != "test-backend-request" ||
		!strings.Contains(accessLog.String(), `"request_id":"test-backend-request"`) {
		t.Fatal("frontend did not preserve the backend request ID")
	}
	r = httptest.NewRequest(http.MethodPost, frontendURL+"/me/privacy", nil)
	r.Header.Set("Origin", "http://localhost:8082")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("frontend accepted a foreign browser write: %d", w.Code)
	}
}

type handlerTransport struct{ handler http.Handler }

func (transport handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	transport.handler.ServeHTTP(w, r)
	response := w.Result()
	response.Request = r
	return response, nil
}
