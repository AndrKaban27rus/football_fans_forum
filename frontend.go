package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
)

func siteHeaders(header http.Header, browserAPI string, development bool) {
	connect := "'self'"
	if browserAPI != "" {
		connect += " " + browserAPI
	}
	header.Set("Referrer-Policy", "strict-origin")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; script-src 'self'; connect-src "+
		connect+"; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	if !development {
		header.Set("Strict-Transport-Security", "max-age=31536000")
	}
}

func hasOrigin(r *http.Request, origin string) bool {
	values := r.Header.Values("Origin")
	return len(values) == 1 && values[0] == origin
}

func requestIP(r *http.Request, trustedProxy string) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if trustedProxy != "" && net.ParseIP(host).Equal(net.ParseIP(trustedProxy)) {
		if ip := net.ParseIP(r.Header.Get("X-Real-IP")); ip != nil {
			return ip.String()
		}
	}
	return host
}

func frontendOriginGuard(origin string, next http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) != 0 && !hasOrigin(r, origin) {
			http.Error(w, "Запрос отклонён", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

func apiCORS(origin string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Vary", "Origin")
		if !hasOrigin(r, origin) {
			http.Error(w, "Запрос отклонён", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodOptions {
			h.Add("Vary", "Access-Control-Request-Method")
			h.Add("Vary", "Access-Control-Request-Headers")
			switch r.Header.Get("Access-Control-Request-Method") {
			case http.MethodGet, http.MethodHead, http.MethodPost:
			default:
				http.Error(w, "Метод не разрешён", http.StatusForbidden)
				return
			}
			for _, line := range r.Header.Values("Access-Control-Request-Headers") {
				for _, field := range strings.Split(line, ",") {
					if !strings.EqualFold(strings.TrimSpace(field), "Content-Type") {
						http.Error(w, "Заголовок не разрешён", http.StatusForbidden)
						return
					}
				}
			}
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
			h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST")
			h.Set("Access-Control-Allow-Headers", "Content-Type")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Credentials", "true")
		next.ServeHTTP(w, r)
	})
}

func runFrontend(ctx context.Context, log *slog.Logger) error {
	development := os.Getenv("FORUM_ENV") == "development"
	origin, err := publicOrigin(os.Getenv("FORUM_ORIGIN"), development)
	if err != nil {
		return errors.New("invalid frontend FORUM_ORIGIN")
	}
	backend, err := parseOrigin(os.Getenv("FORUM_API_URL"))
	if err != nil {
		return errors.New("invalid frontend FORUM_API_URL")
	}
	browserAPI := os.Getenv("FORUM_BROWSER_API_ORIGIN")
	if browserAPI != "" {
		publicAPI, err := publicOrigin(browserAPI, development)
		if err != nil || publicAPI.Hostname() != origin.Hostname() || publicAPI.Scheme != origin.Scheme ||
			publicAPI.Host == origin.Host {
			return errors.New("FORUM_BROWSER_API_ORIGIN must use the frontend scheme and hostname on a different port")
		}
	}
	trustedProxy := os.Getenv("FORUM_TRUSTED_PROXY")
	if trustedProxy != "" && net.ParseIP(trustedProxy) == nil {
		return errors.New("FORUM_TRUSTED_PROXY must be a single IP")
	}
	address := os.Getenv("FORUM_LISTEN")
	if address == "" {
		address = ":8080"
	}
	cfg := frontendConfig{origin: origin, backend: backend, browserAPI: browserAPI, trustedProxy: trustedProxy, development: development}
	return serveHTTP(ctx, address, cfg.routes(log, nil), log)
}

type frontendConfig struct {
	origin, backend          *url.URL
	browserAPI, trustedProxy string
	development              bool
}

func (cfg frontendConfig) routes(log *slog.Logger, transport http.RoundTripper) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(cfg.backend)
			pr.Out.Header.Set("Origin", cfg.origin.String())
			pr.Out.Header.Set("X-Real-IP", requestIP(pr.In, cfg.trustedProxy))
		},
		ModifyResponse: func(response *http.Response) error {
			for _, field := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials",
				"Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Access-Control-Max-Age"} {
				response.Header.Del(field)
			}
			siteHeaders(response.Header, cfg.browserAPI, cfg.development)
			kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
			if kind != "application/json" || response.Header.Get("X-Forum-Page") != "1" {
				return nil
			}
			response.Header.Del("X-Forum-Page")
			if response.Request.Method == http.MethodHead {
				response.Header.Set("Content-Type", "text/html; charset=utf-8")
				response.Header.Del("Content-Length")
				response.ContentLength = -1
				return nil
			}
			defer response.Body.Close()
			var data page
			if err := json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&data); err != nil {
				return err
			}
			data.BrowserAPI = cfg.browserAPI
			html, err := renderPage(data)
			if err != nil {
				return err
			}
			response.Body = io.NopCloser(bytes.NewReader(html))
			response.ContentLength = int64(len(html))
			response.Header.Set("Content-Length", strconv.Itoa(len(html)))
			response.Header.Set("Content-Type", "text/html; charset=utf-8")
			response.Header.Del("Content-Encoding")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			log.Error("frontend_backend_unavailable", "request_id", w.Header().Get("X-Request-ID"))
			http.Error(w, "Сервер форума временно недоступен.", http.StatusBadGateway)
		},
	}
	mux := http.NewServeMux()
	registerStaticAssets(mux)
	mux.Handle("/", proxy)
	handler := frontendOriginGuard(cfg.origin.String(), mux)
	return logRequests(log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		siteHeaders(w.Header(), cfg.browserAPI, cfg.development)
		if r.Host != cfg.origin.Host {
			http.Error(w, "Откройте форум по настроенному адресу.", http.StatusMisdirectedRequest)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}
