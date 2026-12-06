package server

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
	"github.com/danzeyanan/fluxgate-qwbg/internal/telemetry"
	"github.com/danzeyanan/fluxgate-qwbg/internal/traffic"
	"github.com/danzeyanan/fluxgate-qwbg/internal/upstream"
)

type cachedAsset struct {
	raw         []byte
	gzipped     []byte
	contentType string
	etag        string
}

type Server struct {
	cfg       config.Config
	transport *netx.TransportBundle
	upstream  *upstream.Client
	store     *store.StateStore
	panelAuth *store.PanelAuth
	breaker   *traffic.ModelBreaker
	ewma      *traffic.EWMATracker
	limiter   *traffic.TokenBucketLimiter
	ringLog   *telemetry.RingLogger
	metrics   *telemetry.Metrics

	flowsMu sync.Mutex
	flows   map[string]upstream.LoginFlow

	assets map[string]cachedAsset
	mux    *http.ServeMux
}

func New(
	cfg config.Config,
	tb *netx.TransportBundle,
	up *upstream.Client,
	st *store.StateStore,
	pa *store.PanelAuth,
	ring *telemetry.RingLogger,
	webFS fs.FS,
) *Server {
	s := &Server{
		cfg:       cfg,
		transport: tb,
		upstream:  up,
		store:     st,
		panelAuth: pa,
		breaker:   traffic.NewModelBreaker(cfg.ModelCooldown, time.Now),
		ewma:      traffic.NewEWMATracker(0.2),
		limiter:   traffic.NewTokenBucketLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst),
		ringLog:   ring,
		metrics:   &telemetry.Metrics{},
		flows:     make(map[string]upstream.LoginFlow),
		assets:    preloadAssets(webFS),
		mux:       http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func preloadAssets(webFS fs.FS) map[string]cachedAsset {
	out := make(map[string]cachedAsset)
	if webFS == nil {
		return out
	}
	files := map[string]string{
		"index.html": "text/html; charset=utf-8",
		"app.css":    "text/css; charset=utf-8",
		"app.js":     "application/javascript; charset=utf-8",
	}
	for name, ctype := range files {
		raw, err := fs.ReadFile(webFS, name)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`

		var gzBuf strings.Builder
		gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
		_, _ = gw.Write(raw)
		_ = gw.Close()

		out[name] = cachedAsset{
			raw:         raw,
			gzipped:     []byte(gzBuf.String()),
			contentType: ctype,
			etag:        etag,
		}
	}
	return out
}

func (s *Server) registerRoutes() {
	// OpenAI-compatible & Anthropic-compatible inference routes
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("GET /v1/v1/models", s.handleModels)
	s.mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	s.mux.HandleFunc("POST /v1/responses", s.handleResponses)
	s.mux.HandleFunc("POST /v1/messages", s.handleAnthropicMessages)
	s.mux.HandleFunc("POST /v1/v1/messages", s.handleAnthropicMessages)
	s.mux.HandleFunc("POST /v1/messages/count_tokens", s.handleAnthropicCountTokens)
	s.mux.HandleFunc("POST /v1/v1/messages/count_tokens", s.handleAnthropicCountTokens)

	// Health & Prometheus observability routes
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)

	// Embedded engineering console (with ETag 304 & Gzip content negotiation)
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/admin", http.StatusTemporaryRedirect)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	})
	s.mux.HandleFunc("GET /admin", s.guardLocalAdmin(s.serveAsset("index.html")))
	s.mux.HandleFunc("GET /admin/", s.guardLocalAdmin(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(path.Clean(r.URL.Path), "/admin")
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			rel = "index.html"
		}
		s.serveAsset(rel)(w, r)
	}))

	// Admin control-plane API
	s.mux.HandleFunc("POST /admin/api/login", s.guardLocalAdmin(s.handleAdminLogin))
	s.mux.HandleFunc("POST /admin/api/boot", s.guardLocalAdmin(s.handleAdminBoot))
	s.mux.HandleFunc("GET /admin/api/session", s.guardLocalAdmin(s.handleAdminSession))
	s.mux.HandleFunc("POST /admin/api/logout", s.guardLocalAdmin(s.requireAdmin(s.handleAdminLogout)))
	s.mux.HandleFunc("POST /admin/api/password", s.guardLocalAdmin(s.requireAdmin(s.handleAdminPassword)))
	s.mux.HandleFunc("GET /admin/api/state", s.guardLocalAdmin(s.requireAdmin(s.handleAdminState)))
	s.mux.HandleFunc("GET /admin/api/stats", s.guardLocalAdmin(s.requireAdmin(s.handleAdminStats)))
	s.mux.HandleFunc("GET /admin/api/logs", s.guardLocalAdmin(s.requireAdmin(s.handleAdminLogs)))
	s.mux.HandleFunc("POST /admin/api/login/start", s.guardLocalAdmin(s.requireAdmin(s.handleOAuthStart)))
	s.mux.HandleFunc("GET /admin/api/login/poll", s.guardLocalAdmin(s.requireAdmin(s.handleOAuthPoll)))
	s.mux.HandleFunc("POST /admin/api/account/refresh", s.guardLocalAdmin(s.requireAdmin(s.handleAccountRefresh)))
	s.mux.HandleFunc("POST /admin/api/account/import", s.guardLocalAdmin(s.requireAdmin(s.handleAccountImport)))
	s.mux.HandleFunc("POST /admin/api/account/delete", s.guardLocalAdmin(s.requireAdmin(s.handleAccountDelete)))
	s.mux.HandleFunc("POST /admin/api/keys", s.guardLocalAdmin(s.requireAdmin(s.handleKeysUpsert)))
	s.mux.HandleFunc("POST /admin/api/keys/reveal", s.guardLocalAdmin(s.requireAdmin(s.handleKeysReveal)))
	s.mux.HandleFunc("POST /admin/api/keys/delete", s.guardLocalAdmin(s.requireAdmin(s.handleKeysDelete)))
	s.mux.HandleFunc("POST /admin/api/routing", s.guardLocalAdmin(s.requireAdmin(s.handleRoutingUpdate)))
	s.mux.HandleFunc("POST /admin/api/test", s.guardLocalAdmin(s.requireAdmin(s.handleProbeTest)))
}

func (s *Server) serveAsset(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		asset, ok := s.assets[name]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "asset not found"})
			return
		}
		w.Header().Set("ETag", asset.etag)
		w.Header().Set("Cache-Control", "no-cache")
		if inm := r.Header.Get("If-None-Match"); inm != "" && strings.Contains(inm, asset.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", asset.contentType)
		w.Header().Set("Vary", "Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && len(asset.gzipped) > 0 {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(asset.gzipped)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(asset.gzipped)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(asset.raw)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(asset.raw)
	}
}

func (s *Server) guardLocalAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !store.IsLocalHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Forbidden host (DNS rebinding guard)"})
			return
		}
		next(w, r)
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := extractBearer(r.Header.Get("Authorization"))
		if !store.ConstantTimeEqual(tok, s.store.AdminToken()) && !s.panelAuth.CheckSession(tok) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "未登录或会话已过期"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	_, hasAcc := s.store.GetAccount()
	info := s.upstream.SignerInfo()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"service":  "fluxgate",
		"wasm":     info.OK,
		"account":  hasAcc,
		"connPool": s.transport.Tracker.Stats(),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !store.IsLocalHost(r.Host) {
		tok := extractBearer(r.Header.Get("Authorization"))
		if !store.ConstantTimeEqual(tok, s.store.AdminToken()) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Forbidden"})
			return
		}
	}
	body := s.metrics.RenderPrometheus(
		s.transport.Tracker.Stats(),
		s.transport.DNSCache.Stats(),
		s.breaker.Snapshot(),
		s.ewma.Snapshot(),
		s.upstream.WasmCalls(),
		s.upstream.SingleflightSaved(),
	)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func extractBearer(hdr string) string {
	raw := strings.TrimSpace(hdr)
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "bearer ") {
		return strings.TrimSpace(raw[7:])
	}
	return ""
}

func readJSONBody(r *http.Request, maxBytes int64) (map[string]any, error) {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, upstream.NewError(400, "invalid_request_error", "读取请求体失败")
	}
	if int64(len(raw)) > maxBytes {
		return nil, upstream.NewError(413, "invalid_request_error", "请求体过大")
	}
	if len(bytesTrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, upstream.NewError(400, "invalid_request_error", "请求体不是合法 JSON")
	}
	return m, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	b, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, message string, retryAfterSec int) {
	if retryAfterSec > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSec))
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": store.Redact(message),
			"type":    code,
			"code":    code,
		},
	})
}

func (s *Server) recordEarlyError(proto, keyName, model string, status int, msg string) {
	s.metrics.TotalErrors.Add(1)
	acc, _ := s.store.GetAccount()
	accLabel := acc.Email
	if accLabel == "" {
		accLabel = acc.UID
	}
	s.ringLog.Record(telemetry.LogEntry{
		Type:     "chat_error",
		Protocol: proto,
		KeyName:  keyName,
		Account:  accLabel,
		Model:    model,
		Status:   status,
		Error:    store.Redact(msg),
	})
}
