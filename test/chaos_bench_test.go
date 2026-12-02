package test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/server"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
	"github.com/danzeyanan/fluxgate-qwbg/internal/telemetry"
	"github.com/danzeyanan/fluxgate-qwbg/internal/upstream"
	"github.com/danzeyanan/fluxgate-qwbg/internal/wasm"
	"github.com/danzeyanan/fluxgate-qwbg/internal/web"
)

type mockSigner struct {
	calls atomic.Uint64
}

func (m *mockSigner) PrepareInfer(_ context.Context, in wasm.InferSignInput) (wasm.InferSignOutput, error) {
	m.calls.Add(1)
	return wasm.InferSignOutput{
		URL: in.Endpoint + "/algo/api/v2/service/pro/sse/agent_chat_generation?Encode=0",
		Headers: map[string]string{
			"Authorization": "Bearer " + in.AccessToken,
			"Cosy-Key":      "mock-cosy-key",
			"Cosy-User":     in.UID,
		},
		Body:     in.Body,
		Duration: 85 * time.Microsecond,
	}, nil
}

func (m *mockSigner) Info() wasm.Info {
	return wasm.Info{OK: true, WasmPath: "mock.wasm", SHA256: "deadbeef12345678", Bytes: 288929, PoolSize: 4}
}

func (m *mockSigner) TotalCalls() uint64            { return m.calls.Load() }
func (m *mockSigner) Close(_ context.Context) error { return nil }

func setupTestGateway(t testing.TB, upstreamURL string, modifyCfg func(*config.Config)) (*httptest.Server, string, *store.StateStore, *telemetry.RingLogger) {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.Load()
	cfg.DataDir = tmpDir
	cfg.GatewayURL = upstreamURL
	cfg.PanelPassword = "test-password-123"
	cfg.RateLimitRPS = 10000
	cfg.RateLimitBurst = 10000
	if modifyCfg != nil {
		modifyCfg(&cfg)
	}

	st, err := store.NewStateStore(tmpDir, "11111111-2222-4333-a444-555555555555", "admin-secret-tok")
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	rem := 1000.0
	tot := 2000.0
	if err := st.SetAccount(store.Account{
		UID:           "u-1001",
		Email:         "dev@example.com",
		Name:          "Dev",
		Access:        "valid-token",
		Refresh:       "ory_rt_valid",
		AccessExpires: time.Now().Add(1 * time.Hour).UnixMilli(),
		MachineID:     st.MachineID(),
		Device:        upstream.BuildDeviceProfile(cfg),
		Status:        "ok",
		LastRefresh:   time.Now().UnixMilli(),
		Quota:         &store.QuotaInfo{Remaining: &rem, Total: &tot},
	}); err != nil {
		t.Fatalf("SetAccount: %v", err)
	}
	keyItem, err := st.CreateKey("bench-key")
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}

	pa, err := store.NewPanelAuth(tmpDir, cfg.PanelPassword)
	if err != nil {
		t.Fatalf("NewPanelAuth: %v", err)
	}
	ring := telemetry.NewRingLogger(tmpDir, 512, 5*time.Second)
	t.Cleanup(func() { ring.Close() })

	tb := netx.NewTransportBundle(5 * time.Minute)
	t.Cleanup(func() { tb.Transport.CloseIdleConnections() })

	upClient := upstream.NewClient(cfg, tb, &mockSigner{}, st)
	srv := server.New(cfg, tb, upClient, st, pa, ring, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, keyItem.Key, st, ring
}

func wrapUpstreamSSEChunk(inner string) string {
	env, _ := json.Marshal(map[string]any{"body": inner})
	return "data: " + string(env) + "\n\n"
}

func TestEndToEndChaosFragmentedSSEAndSecurityHeaders(t *testing.T) {
	var seenEffort atomic.Value

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var reqMap map[string]any
		_ = json.Unmarshal(raw, &reqMap)
		if params, ok := reqMap["parameters"].(map[string]any); ok {
			if ef, ok := params["reasoning_effort"].(string); ok {
				seenEffort.Store(ef)
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		frames := wrapUpstreamSSEChunk(`{"id":"c-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"reasoning_content":"先思考TCP窗口…"}}]}`) +
			wrapUpstreamSSEChunk(`{"id":"c-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"你好，FluxGate 🚀"},"finish_reason":"stop"}]}`) +
			wrapUpstreamSSEChunk(`[DONE]`)

		// Drip in 3-byte fragments to stress UTF-8 multi-byte boundaries & packet coalescing
		b := []byte(frames)
		for i := 0; i < len(b); i += 3 {
			end := min(i+3, len(b))
			_, _ = w.Write(b[i:end])
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(t, mockUpstream.URL, nil)

	// 1. Non-stream & Stream calls (verifies connection reuse on 2nd request + model rewrite + reasoning_effort)
	for _, streamMode := range []bool{false, true} {
		reqBody, _ := json.Marshal(map[string]any{
			"model":            "qwen3.8max",
			"reasoning_effort": "high",
			"stream":           streamMode,
			"messages":         []map[string]string{{"role": "user", "content": "测试"}},
		})
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("chat request failed: %v", err)
		}
		outBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(outBytes))
		}
		outStr := string(outBytes)
		if !strings.Contains(outStr, `"model":"qwen3.8max"`) || !strings.Contains(outStr, "你好，FluxGate 🚀") {
			t.Fatalf("unexpected response payload (stream=%v): %s", streamMode, outStr)
		}
	}

	if got, _ := seenEffort.Load().(string); got != "high" {
		t.Fatalf("expected reasoning_effort=high forwarded upstream, got %q", got)
	}

	// 2. Verify /admin Gzip negotiation, ETag 304 Not Modified, and DNS Rebinding guard
	rawTransport := &http.Transport{}
	defer rawTransport.CloseIdleConnections()

	adminReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/admin", nil)
	adminReq.Host = "127.0.0.1:4022"
	adminReq.Header.Set("Accept-Encoding", "gzip")
	adminResp, err := rawTransport.RoundTrip(adminReq)
	if err != nil {
		t.Fatalf("admin roundtrip: %v", err)
	}
	etag := adminResp.Header.Get("ETag")
	if adminResp.Header.Get("Content-Encoding") != "gzip" || etag == "" {
		t.Fatalf("expected gzip + ETag on /admin, got encoding=%q etag=%q", adminResp.Header.Get("Content-Encoding"), etag)
	}
	zr, err := gzip.NewReader(adminResp.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	htmlBytes, _ := io.ReadAll(zr)
	adminResp.Body.Close()
	if !strings.Contains(string(htmlBytes), "FluxGate") {
		t.Fatalf("unexpected /admin HTML")
	}

	// Conditional ETag -> 304 Not Modified
	condReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/admin", nil)
	condReq.Host = "127.0.0.1:4022"
	condReq.Header.Set("If-None-Match", etag)
	condResp, err := rawTransport.RoundTrip(condReq)
	if err != nil {
		t.Fatalf("cond roundtrip: %v", err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", condResp.StatusCode)
	}

	// DNS Rebinding attack simulation -> 403 Forbidden
	evilReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/admin", nil)
	evilReq.Host = "attacker-rebind.com"
	evilResp, err := rawTransport.RoundTrip(evilReq)
	if err != nil {
		t.Fatalf("evil roundtrip: %v", err)
	}
	evilResp.Body.Close()
	if evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on foreign Host header, got %d", evilResp.StatusCode)
	}
}

func TestEndToEndClientDisconnectCascadesUpstreamCancel(t *testing.T) {
	upstreamCanceled := make(chan struct{})
	upstreamStarted := make(chan struct{})

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(wrapUpstreamSSEChunk(`{"id":"c-2","choices":[{"index":0,"delta":{"content":"start"}}]}`)))
		if fl != nil {
			fl.Flush()
		}
		close(upstreamStarted)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(t, mockUpstream.URL, nil)

	// Dial raw TCP socket as slow/disconnecting client
	uHost := strings.TrimPrefix(gw.URL, "http://")
	conn, err := net.DialTimeout("tcp", uHost, 2*time.Second)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	body := `{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"stream forever"}]}`
	rawHTTP := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		uHost, apiKey, len(body), body)
	_, _ = conn.Write([]byte(rawHTTP))

	<-upstreamStarted
	rd := bufio.NewReader(conn)
	_, _ = rd.ReadString('\n') // Read HTTP/1.1 200 OK
	_ = conn.Close()           // Abruptly drop client TCP connection

	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected upstream HTTP stream canceled promptly after client disconnect")
	}
}

func TestEndToEnd401SingleflightAnd429ModelCircuitIsolation(t *testing.T) {
	var (
		refreshCalls   atomic.Int32
		staleAuthHits  atomic.Int32
		deepseekHits   atomic.Int32
		currentAccess  atomic.Value
	)
	currentAccess.Store("fresh-access-v2")
	const concurrency = 16

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/deviceToken/refresh"):
			refreshCalls.Add(1)
			time.Sleep(40 * time.Millisecond) // Hold window so concurrent 401s coalesce in Singleflight
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"access_token":  currentAccess.Load().(string),
					"refresh_token": "ory_rt_v2",
					"expires_in":    3600,
				},
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/account-context"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"user":  map[string]any{"id": "u-1001", "email": "dev@example.com"},
					"quota": map[string]any{"remaining": 500, "total": 1000},
				},
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/adapter/user/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"balance": 500}})

		case r.URL.Path == "/algo/api/v2/service/pro/sse/agent_chat_generation":
			if r.Header.Get("Authorization") != "Bearer "+currentAccess.Load().(string) {
				if staleAuthHits.Add(1) == concurrency {
					// Deterministically delay straggler #16 so its 401 arrives AFTER peers #1..15 finished Singleflight refresh!
					time.Sleep(90 * time.Millisecond)
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"401","message":"INVALID_TOKEN"}`))
				return
			}
			modelKey := r.Header.Get("X-Model-Key")
			if modelKey == "deepseek-flash" {
				deepseekHits.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"code":429,"message":"model rate limit exceeded"}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				wrapUpstreamSSEChunk(`{"id":"ok-1","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}]}`) +
					wrapUpstreamSSEChunk(`[DONE]`),
			))
		}
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(t, mockUpstream.URL, func(c *config.Config) {
		c.ModelCooldown = 30 * time.Second
	})

	// 1. Fire 16 concurrent requests across both /v1/chat/completions and /v1/responses with stale initial token ("valid-token" != "fresh-access-v2"),
	// including a deterministic late-arriving straggler 401 after Singleflight completes.
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for idx := range concurrency {
		go func(i int) {
			defer wg.Done()
			var req *http.Request
			if i%2 == 0 {
				b := []byte(`{"model":"qwen4-max","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
				req, _ = http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(b))
			} else {
				b := []byte(`{"model":"qwen4-max","stream":false,"input":"hi"}`)
				req, _ = http.NewRequest(http.MethodPost, gw.URL+"/v1/responses", bytes.NewReader(b))
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("request err: %v", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				raw, _ := io.ReadAll(resp.Body)
				t.Errorf("expected 200 after auto-refresh, got %d: %s", resp.StatusCode, string(raw))
			}
		}(idx)
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected Singleflight to coalesce 16 concurrent 401s into 1 refresh call, got %d", got)
	}

	// 2. Call deepseek-flash -> hits 429 once (no single-account 429 retry!) and opens circuit breaker
	for i := range 3 {
		b := []byte(`{"model":"deepseek-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attempt %d: expected 429, got %d", i, resp.StatusCode)
		}
	}
	if hits := deepseekHits.Load(); hits != 1 {
		t.Fatalf("expected circuit breaker to shield upstream after 1st 429 (0 retries, 0 extra hits), got %d hits", hits)
	}

	// 3. Meanwhile qwen4-max on the same account remains healthy (200 OK)
	b := []byte(`{"model":"qwen4-max","stream":false,"messages":[{"role":"user","content":"still alive"}]}`)
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected qwen4-max unaffected by deepseek-flash breaker, got %d", resp.StatusCode)
	}
}

func TestEndToEndArraySystemDefaultReasoningSuffixesAndOrphanToolCompaction(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []map[string]any
	)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		env["_x_model_key"] = r.Header.Get("X-Model-Key")
		mu.Lock()
		captured = append(captured, env)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(
			wrapUpstreamSSEChunk(`{"id":"sys-1","choices":[{"index":0,"delta":{"content":"pong"},"finish_reason":"stop"}]}`) +
				wrapUpstreamSSEChunk(`[DONE]`),
		))
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(t, mockUpstream.URL, nil)

	// Check /v1/models advertises reasoning: true
	modelsReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+apiKey)
	modelsResp, err := http.DefaultClient.Do(modelsReq)
	if err != nil {
		t.Fatalf("GET /v1/models failed: %v", err)
	}
	var modelsBody map[string]any
	_ = json.NewDecoder(modelsResp.Body).Decode(&modelsBody)
	modelsResp.Body.Close()
	modelItems, _ := modelsBody["data"].([]any)
	if len(modelItems) == 0 {
		t.Fatalf("expected non-empty /v1/models catalog")
	}
	if firstModel, _ := modelItems[0].(map[string]any); firstModel["reasoning"] != true {
		t.Fatalf("expected /v1/models reasoning=true, got %+v", firstModel)
	}

	// Case 1: Array system + developer blocks (with cache_control), NO explicit thinking parameter -> default-on reasoning + orphan tool compaction fallback
	req1, _ := json.Marshal(map[string]any{
		"model":  "qwen3.8max",
		"stream": false,
		"messages": []any{
			map[string]any{
				"role":          "system",
				"cache_control": map[string]any{"type": "ephemeral"},
				"content": []any{
					map[string]any{
						"type":          "text",
						"text":          "System Rule A",
						"cache_control": map[string]any{"type": "ephemeral"},
					},
				},
			},
			map[string]any{
				"role": "developer",
				"content": []any{
					map[string]any{"type": "input_text", "text": "Developer Rule B"},
				},
			},
			// Orphan tool message left over after sliding-window compaction (no preceding assistant tool_calls)
			map[string]any{
				"role":         "tool",
				"tool_call_id": "call_compacted_old",
				"content":      "exit code 0: build ok",
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "Continue task"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/arch.png"}},
				},
			},
		},
	})
	httpReq1, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(req1))
	httpReq1.Header.Set("Authorization", "Bearer "+apiKey)
	resp1, err := http.DefaultClient.Do(httpReq1)
	if err != nil {
		t.Fatalf("req1 failed: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK with orphan tool message compaction fallback, got %d: %s", resp1.StatusCode, string(body1))
	}

	// Case 2: Model suffix ":nothink" disables thinking without extra params and rewrites clean model ID
	req2, _ := json.Marshal(map[string]any{
		"model":    "deepseek-flash:nothink",
		"stream":   false,
		"messages": []map[string]string{{"role": "user", "content": "quick ping"}},
	})
	httpReq2, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(req2))
	httpReq2.Header.Set("Authorization", "Bearer "+apiKey)
	resp2, err := http.DefaultClient.Do(httpReq2)
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	var out2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&out2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || out2["model"] != "deepseek-flash" {
		t.Fatalf("expected 200 and clean model=deepseek-flash, got status=%d model=%v", resp2.StatusCode, out2["model"])
	}

	// Case 3: Model suffix ":high" forces reasoning on + effort="high" even when enable_thinking=false is also present
	req3, _ := json.Marshal(map[string]any{
		"model":           "glm-5.4:high",
		"enable_thinking": false,
		"stream":          false,
		"messages":        []map[string]string{{"role": "user", "content": "deep solve"}},
	})
	httpReq3, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(req3))
	httpReq3.Header.Set("Authorization", "Bearer "+apiKey)
	resp3, err := http.DefaultClient.Do(httpReq3)
	if err != nil {
		t.Fatalf("req3 failed: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on glm-5.4:high, got %d", resp3.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 captured upstream envelopes, got %d", len(captured))
	}

	// Verify Case 1 upstream envelope
	env1 := captured[0]
	if gotSys, _ := env1["system"].(string); gotSys != "System Rule A\n\nDeveloper Rule B" {
		t.Fatalf("expected extracted array system prompt, got %q", gotSys)
	}
	mc1, _ := env1["model_config"].(map[string]any)
	if mc1["is_reasoning"] != true {
		t.Fatalf("expected default-on is_reasoning=true, got %v", mc1["is_reasoning"])
	}
	cc1, _ := env1["chat_context"].(map[string]any)
	imgs1, _ := cc1["imageUrls"].([]any)
	if len(imgs1) != 1 || imgs1[0] != "https://example.com/arch.png" {
		t.Fatalf("expected extracted imageUrls, got %v", cc1["imageUrls"])
	}
	msgs1, _ := env1["messages"].([]any)
	if len(msgs1) != 4 {
		t.Fatalf("expected 4 normalized messages, got %d", len(msgs1))
	}
	orphanDegraded, _ := msgs1[2].(map[string]any)
	if orphanDegraded["role"] != "user" || !strings.Contains(fmt.Sprint(orphanDegraded["content"]), "[Tool Result]: exit code 0: build ok") {
		t.Fatalf("expected orphan tool message degraded to user context, got %+v", orphanDegraded)
	}

	// Verify Case 2 (:nothink)
	env2 := captured[1]
	mc2, _ := env2["model_config"].(map[string]any)
	if env2["_x_model_key"] != "deepseek-flash" || mc2["is_reasoning"] != false {
		t.Fatalf("expected deepseek-flash with is_reasoning=false on :nothink, got key=%v reasoning=%v", env2["_x_model_key"], mc2["is_reasoning"])
	}

	// Verify Case 3 (:high precedence)
	env3 := captured[2]
	mc3, _ := env3["model_config"].(map[string]any)
	params3, _ := env3["parameters"].(map[string]any)
	if env3["_x_model_key"] != "glm-5.4" || mc3["is_reasoning"] != true || params3["reasoning_effort"] != "high" {
		t.Fatalf("expected glm-5.4 with is_reasoning=true and reasoning_effort=high, got mc=%+v params=%+v", mc3, params3)
	}
}

func TestEndToEndMultiTurnReasoningVaultBackfillAndFinishReasonAutoFix(t *testing.T) {
	var turn atomic.Int32
	var turn2UpstreamEnv atomic.Value

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := turn.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var env map[string]any
		_ = json.Unmarshal(raw, &env)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		if cur == 1 {
			// Turn 1: Upstream emits non-standard "reasoning_text", calls a tool, and mistakenly sets finish_reason="stop"
			frames := wrapUpstreamSSEChunk(`{"id":"turn-1","choices":[{"index":0,"delta":{"reasoning_text":"先检查 go.mod 依赖树，再定位调用方。"}}]}`) +
				wrapUpstreamSSEChunk(`{"id":"turn-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_vault_001","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"go.mod\"}"}}]},"finish_reason":"stop"}]}`) +
				wrapUpstreamSSEChunk(`[DONE]`)
			_, _ = w.Write([]byte(frames))
			return
		}

		// Turn 2: Capture upstream payload to verify ReasoningVault restored reasoning_content
		turn2UpstreamEnv.Store(env)
		frames := wrapUpstreamSSEChunk(`{"id":"turn-2","choices":[{"index":0,"delta":{"reasoning_content":"已读取 go.mod，准备给出结论。","content":"模块名为 github.com/danzeyanan/fluxgate-qwbg"},"finish_reason":"stop"}]}`) +
			wrapUpstreamSSEChunk(`[DONE]`)
		_, _ = w.Write([]byte(frames))
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(t, mockUpstream.URL, nil)

	// Turn 1 (Streaming): Verify reasoning_text -> reasoning_content unification AND finish_reason: "stop" -> "tool_calls"
	turn1Body, _ := json.Marshal(map[string]any{
		"model":  "glm-5.4",
		"stream": true,
		"messages": []any{
			map[string]any{"role": "user", "content": "读取 go.mod 看模块名"},
		},
		"tools": []any{
			map[string]any{
				"type":   "function",
				"strict": true,
				"function": map[string]any{
					"name":       "read_file",
					"strict":     true,
					"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
				},
			},
		},
	})
	req1, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(turn1Body))
	req1.Header.Set("Authorization", "Bearer "+apiKey)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("turn 1 err: %v", err)
	}
	sse1Bytes, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	sse1 := string(sse1Bytes)

	if !strings.Contains(sse1, `"reasoning_content":"先检查 go.mod 依赖树，再定位调用方。"`) {
		t.Fatalf("expected unified reasoning_content in stream, got: %s", sse1)
	}
	if strings.Contains(sse1, `"reasoning_text"`) {
		t.Fatalf("expected duplicate reasoning_text stripped from stream, got: %s", sse1)
	}
	if !strings.Contains(sse1, `"finish_reason":"tool_calls"`) {
		t.Fatalf("expected finish_reason auto-corrected from stop to tool_calls, got: %s", sse1)
	}

	// Turn 2 (Non-streaming): Client sends back assistant tool_calls WITHOUT reasoning_content!
	turn2Body, _ := json.Marshal(map[string]any{
		"model":  "glm-5.4",
		"stream": false,
		"messages": []any{
			map[string]any{"role": "user", "content": "读取 go.mod 看模块名"},
			map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{
					map[string]any{
						"id":   "call_vault_001",
						"type": "function",
						"function": map[string]any{
							"name":      "read_file",
							"arguments": `{"path":"go.mod"}`,
						},
					},
				},
			},
			map[string]any{
				"role":         "tool",
				"tool_call_id": "call_vault_001",
				"content":      "module github.com/danzeyanan/fluxgate-qwbg\n\ngo 1.24",
			},
		},
	})
	req2, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(turn2Body))
	req2.Header.Set("Authorization", "Bearer "+apiKey)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("turn 2 err: %v", err)
	}
	resp2Bytes, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("turn 2 status %d: %s", resp2.StatusCode, string(resp2Bytes))
	}

	env2, _ := turn2UpstreamEnv.Load().(map[string]any)
	msgs2, _ := env2["messages"].([]any)
	if len(msgs2) != 3 {
		t.Fatalf("expected 3 messages in turn 2 upstream payload, got %d", len(msgs2))
	}
	assistantMsg, _ := msgs2[1].(map[string]any)
	if gotRC, _ := assistantMsg["reasoning_content"].(string); gotRC != "先检查 go.mod 依赖树，再定位调用方。" {
		t.Fatalf("expected ReasoningVault to auto-backfill reasoning_content, got %q (msg=%+v)", gotRC, assistantMsg)
	}
}

type parsedSSEFrame struct {
	Event string
	Data  string
}

func parseRawSSEStream(raw string) ([]parsedSSEFrame, []string) {
	var frames []parsedSSEFrame
	var comments []string
	var curEvent string
	var dataLines []string

	flush := func() {
		if curEvent != "" || len(dataLines) > 0 {
			frames = append(frames, parsedSSEFrame{
				Event: curEvent,
				Data:  strings.Join(dataLines, "\n"),
			})
			curEvent = ""
			dataLines = nil
		}
	}

	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			comments = append(comments, line)
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	return frames, comments
}

func TestEndToEndResponsesAPIStreamingNonStreamingAndAdminProbe(t *testing.T) {
	var lastUpstreamEnv atomic.Value

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		lastUpstreamEnv.Store(env)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		// Emit reasoning delta -> text delta -> fragmented tool_calls delta -> usage + finish_reason
		frames := wrapUpstreamSSEChunk(`{"id":"resp-up-1","choices":[{"index":0,"delta":{"reasoning_text":"分析补丁上下文…"}}]}`) +
			wrapUpstreamSSEChunk(`{"id":"resp-up-1","choices":[{"index":0,"delta":{"content":"正在执行工具检查。"}}]}`) +
			wrapUpstreamSSEChunk(`{"id":"resp-up-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_codex_99","type":"function","function":{"name":"exec_cmd","arguments":"{\"cmd\":"}}]}}]}`) +
			wrapUpstreamSSEChunk(`{"id":"resp-up-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"git status\"}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":45,"total_tokens":165,"completion_tokens_details":{"reasoning_tokens":18}}}`) +
			wrapUpstreamSSEChunk(`[DONE]`)

		for i := 0; i < len(frames); i += 7 {
			end := min(i+7, len(frames))
			_, _ = w.Write([]byte(frames[i:end]))
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer mockUpstream.Close()

	gw, apiKey, st, ring := setupTestGateway(t, mockUpstream.URL, nil)

	responsesReqPayload := map[string]any{
		"model":             "qwen3.8max",
		"instructions":      "你是 Codex 终端工程助手。",
		"max_output_tokens": 4096,
		"reasoning":         map[string]any{"effort": "high"},
		"input": []any{
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": "先看工作区状态"},
				},
			},
			map[string]any{
				"type":      "function_call",
				"id":        "fc_prev_1",
				"call_id":   "call_prev_1|fc_prev_1",
				"name":      "pwd",
				"arguments": "{}",
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": "call_prev_1|fc_prev_1",
				"output":  "/home/lanzao/tools/fluxgate",
			},
		},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "exec_cmd",
				"description": "Run shell command",
				"strict":      true,
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"cmd": map[string]any{"type": "string"}},
					"required":   []string{"cmd"},
				},
			},
			map[string]any{
				"type":        "custom",
				"name":        "apply_patch",
				"description": "Apply unified patch",
			},
		},
	}

	// 1. Streaming POST /v1/responses
	responsesReqPayload["stream"] = true
	streamBody, _ := json.Marshal(responsesReqPayload)
	sReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/responses", bytes.NewReader(streamBody))
	sReq.Header.Set("Authorization", "Bearer "+apiKey)
	sReq.Header.Set("Content-Type", "application/json")
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatalf("POST /v1/responses stream failed: %v", err)
	}
	rawSSEBytes, _ := io.ReadAll(sResp.Body)
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for streaming /v1/responses, got %d: %s", sResp.StatusCode, string(rawSSEBytes))
	}

	rawSSEStr := string(rawSSEBytes)
	if strings.Contains(rawSSEStr, "data: [DONE]") {
		t.Fatalf("expected SuppressDoneMarker to omit data: [DONE] on /v1/responses, got:\n%s", rawSSEStr)
	}

	sseFrames, _ := parseRawSSEStream(rawSSEStr)
	if len(sseFrames) == 0 {
		t.Fatalf("expected non-empty Responses SSE frames")
	}

	// Verify monotonic sequence_number starting at 0 and required ordered semantic events
	expectedOrder := []string{
		"response.created",
		"response.in_progress",
		"response.reasoning_summary_text.delta",
		"response.output_text.delta",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	orderCursor := 0
	for idx, f := range sseFrames {
		if f.Event == "" {
			t.Fatalf("frame %d missing SSE event header: %+v", idx, f)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(f.Data), &payload); err != nil {
			t.Fatalf("frame %d (%s) invalid JSON: %v", idx, f.Event, err)
		}
		if gotSeq := int(payload["sequence_number"].(float64)); gotSeq != idx {
			t.Fatalf("expected monotonic sequence_number=%d, got %d on %s", idx, gotSeq, f.Event)
		}
		if orderCursor < len(expectedOrder) && f.Event == expectedOrder[orderCursor] {
			orderCursor++
		}
	}
	if orderCursor != len(expectedOrder) {
		t.Fatalf("missing expected SSE event in sequence; matched up to %d (%q)", orderCursor, expectedOrder[orderCursor])
	}
	lastFrame := sseFrames[len(sseFrames)-1]
	if lastFrame.Event != "response.completed" {
		t.Fatalf("expected terminal event response.completed, got %q", lastFrame.Event)
	}

	// Verify upstream envelope converted instructions, tool call history, and custom tool cleanly
	upEnv, _ := lastUpstreamEnv.Load().(map[string]any)
	if upEnv["system"] != "你是 Codex 终端工程助手。" {
		t.Fatalf("expected instructions mapped to top-level system, got %v", upEnv["system"])
	}
	upTools, _ := upEnv["tools"].([]any)
	if len(upTools) != 2 {
		t.Fatalf("expected 2 normalized tools (function + custom), got %d", len(upTools))
	}

	// 2. Non-streaming POST /v1/responses
	responsesReqPayload["stream"] = false
	nonStreamBody, _ := json.Marshal(responsesReqPayload)
	nsReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/responses", bytes.NewReader(nonStreamBody))
	nsReq.Header.Set("Authorization", "Bearer "+apiKey)
	nsReq.Header.Set("Content-Type", "application/json")
	nsResp, err := http.DefaultClient.Do(nsReq)
	if err != nil {
		t.Fatalf("POST /v1/responses non-stream failed: %v", err)
	}
	var respJSON map[string]any
	if err := json.NewDecoder(nsResp.Body).Decode(&respJSON); err != nil {
		t.Fatalf("decode non-stream responses JSON: %v", err)
	}
	nsResp.Body.Close()
	if nsResp.StatusCode != http.StatusOK || respJSON["object"] != "response" || respJSON["status"] != "completed" {
		t.Fatalf("unexpected non-stream /v1/responses result: status=%d body=%+v", nsResp.StatusCode, respJSON)
	}
	outItems, _ := respJSON["output"].([]any)
	if len(outItems) != 3 {
		t.Fatalf("expected 3 output items (reasoning, message, function_call), got %d: %+v", len(outItems), outItems)
	}
	fcItem, _ := outItems[2].(map[string]any)
	if fcItem["type"] != "function_call" || fcItem["call_id"] != "call_codex_99" || fcItem["arguments"] != `{"cmd":"git status"}` {
		t.Fatalf("unexpected function_call item: %+v", fcItem)
	}

	// 3. Admin live probe with protocol == "responses" + RingLogger protocol tagging check
	probePayload, _ := json.Marshal(map[string]any{
		"model":            "deepseek-flash",
		"protocol":         "responses",
		"reasoning_effort": "high",
		"prompt":           "probe test",
	})
	probeReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/admin/api/test", bytes.NewReader(probePayload))
	probeReq.Host = "127.0.0.1:4022"
	probeReq.Header.Set("Authorization", "Bearer "+st.AdminToken())
	probeReq.Header.Set("Content-Type", "application/json")
	probeResp, err := http.DefaultClient.Do(probeReq)
	if err != nil {
		t.Fatalf("admin probe responses failed: %v", err)
	}
	var probeOut map[string]any
	_ = json.NewDecoder(probeResp.Body).Decode(&probeOut)
	probeResp.Body.Close()
	if probeResp.StatusCode != http.StatusOK || probeOut["ok"] != true || probeOut["protocol"] != "responses" {
		t.Fatalf("expected admin probe responses ok=true, got status=%d body=%+v", probeResp.StatusCode, probeOut)
	}
	if probeOut["reasoning"] != "分析补丁上下文…" || probeOut["text"] != "正在执行工具检查。" {
		t.Fatalf("unexpected admin probe extracted reasoning/text: %+v", probeOut)
	}

	recentLogs := ring.Recent(10)
	sawResponsesProto := false
	for _, entry := range recentLogs {
		if entry.Protocol == "responses" {
			sawResponsesProto = true
			break
		}
	}
	if !sawResponsesProto {
		t.Fatalf("expected RingLogger to record Protocol=\"responses\", got %+v", recentLogs)
	}
}

func TestEndToEndClaudeCodeAnthropicMessagesAndDynamicRouting(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []map[string]any
		callSeq  atomic.Int32
	)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seq := callSeq.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		env["_x_model_key"] = r.Header.Get("X-Model-Key")
		mu.Lock()
		captured = append(captured, env)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)

		if seq == 1 {
			// Turn 1: Claude Code streaming call -> upstream emits reasoning_text + fragmented tool_calls + finish_reason="stop"
			frames := wrapUpstreamSSEChunk(`{"id":"anth-1","choices":[{"index":0,"delta":{"reasoning_text":"先检查 Makefile 编译目标…"}}]}`) +
				wrapUpstreamSSEChunk(`{"id":"anth-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_cc_01","type":"function","function":{"name":"Bash","arguments":"{\"command\":"}}]}}]}`) +
				wrapUpstreamSSEChunk(`{"id":"anth-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"make test\"}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":210,"completion_tokens":55,"total_tokens":265}}`) +
				wrapUpstreamSSEChunk(`[DONE]`)
			for i := 0; i < len(frames); i += 9 {
				end := min(i+9, len(frames))
				_, _ = w.Write([]byte(frames[i:end]))
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}

		// Subsequent turns: emit thinking + final answer text
		frames := wrapUpstreamSSEChunk(`{"id":"anth-2","choices":[{"index":0,"delta":{"reasoning_content":"工具报错已定位，给出修复命令。","content":"请先安装依赖再重试。"},"finish_reason":"stop"}],"usage":{"prompt_tokens":340,"completion_tokens":42}}`) +
			wrapUpstreamSSEChunk(`[DONE]`)
		_, _ = w.Write([]byte(frames))
	}))
	defer mockUpstream.Close()

	gw, apiKey, st, ring := setupTestGateway(t, mockUpstream.URL, nil)

	// 1. Verify POST /v1/messages/count_tokens (and /v1/v1/messages/count_tokens) using x-api-key header
	for _, ctPath := range []string{"/v1/messages/count_tokens", "/v1/v1/messages/count_tokens"} {
		ctBody, _ := json.Marshal(map[string]any{
			"model":  "claude-sonnet-4-5-20250929",
			"system": "You are Claude Code.",
			"messages": []any{
				map[string]any{"role": "user", "content": "Count tokens in this repository prompt"},
			},
		})
		ctReq, _ := http.NewRequest(http.MethodPost, gw.URL+ctPath, bytes.NewReader(ctBody))
		ctReq.Header.Set("x-api-key", apiKey)
		ctReq.Header.Set("Content-Type", "application/json")
		ctResp, err := http.DefaultClient.Do(ctReq)
		if err != nil {
			t.Fatalf("%s err: %v", ctPath, err)
		}
		var ctOut map[string]any
		_ = json.NewDecoder(ctResp.Body).Decode(&ctOut)
		ctResp.Body.Close()
		if ctResp.StatusCode != http.StatusOK || int(ctOut["input_tokens"].(float64)) < 5 {
			t.Fatalf("expected valid input_tokens on %s, got status=%d body=%+v", ctPath, ctResp.StatusCode, ctOut)
		}
	}

	// 2. Round 1 Streaming POST /v1/messages with x-api-key, claude-sonnet-4-5, thinking budget 16000, and tools
	turn1Payload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 8192,
		"stream":     true,
		"thinking":   map[string]any{"type": "enabled", "budget_tokens": 16000},
		"system": []any{
			map[string]any{
				"type":          "text",
				"text":          "You are Claude Code, Anthropic's CLI agent.",
				"cache_control": map[string]any{"type": "ephemeral"},
			},
		},
		"tools": []any{
			map[string]any{
				"name":        "Bash",
				"description": "Execute bash command",
				"input_schema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"command": map[string]any{"type": "string"}},
					"required":   []string{"command"},
				},
			},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "Run make test"},
		},
	})
	mReq1, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", bytes.NewReader(turn1Payload))
	mReq1.Header.Set("x-api-key", apiKey)
	mReq1.Header.Set("anthropic-version", "2023-06-01")
	mReq1.Header.Set("Content-Type", "application/json")
	mResp1, err := http.DefaultClient.Do(mReq1)
	if err != nil {
		t.Fatalf("POST /v1/messages turn 1 failed: %v", err)
	}
	rawSSE1Bytes, _ := io.ReadAll(mResp1.Body)
	mResp1.Body.Close()
	if mResp1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on /v1/messages, got %d: %s", mResp1.StatusCode, string(rawSSE1Bytes))
	}
	if gotRouted := mResp1.Header.Get("X-FluxGate-Routed-Model"); gotRouted != "qwen3.8max" {
		t.Fatalf("expected default pro routing to qwen3.8max, got %q", gotRouted)
	}
	rawSSE1 := string(rawSSE1Bytes)
	if strings.Contains(rawSSE1, "data: [DONE]") {
		t.Fatalf("Anthropic SSE must NOT emit data: [DONE], got:\n%s", rawSSE1)
	}

	frames1, _ := parseRawSSEStream(rawSSE1)
	var (
		sawMsgStart   bool
		sawThinkDelta bool
		sawSigDelta   bool
		sawInputJSON  bool
		sawToolStop   bool
		sawMsgStop    bool
		collectedSig  string
		collectedArgs strings.Builder
	)
	for _, f := range frames1 {
		var d map[string]any
		if err := json.Unmarshal([]byte(f.Data), &d); err != nil {
			t.Fatalf("invalid JSON in Anthropic SSE frame (%s): %v", f.Event, err)
		}
		switch f.Event {
		case "message_start":
			sawMsgStart = true
			msgObj, _ := d["message"].(map[string]any)
			if msgObj["model"] != "claude-sonnet-4-5" {
				t.Fatalf("expected message_start to preserve requested model claude-sonnet-4-5, got %v", msgObj["model"])
			}
		case "content_block_delta":
			deltaObj, _ := d["delta"].(map[string]any)
			switch deltaObj["type"] {
			case "thinking_delta":
				sawThinkDelta = true
			case "signature_delta":
				sawSigDelta = true
				collectedSig, _ = deltaObj["signature"].(string)
			case "input_json_delta":
				sawInputJSON = true
				part, _ := deltaObj["partial_json"].(string)
				collectedArgs.WriteString(part)
			}
		case "message_delta":
			deltaObj, _ := d["delta"].(map[string]any)
			if deltaObj["stop_reason"] == "tool_use" {
				sawToolStop = true
			}
		case "message_stop":
			sawMsgStop = true
		}
	}
	if !sawMsgStart || !sawThinkDelta || !sawSigDelta || !sawInputJSON || !sawToolStop || !sawMsgStop {
		t.Fatalf("incomplete Anthropic SSE lifecycle: start=%v think=%v sig=%v json=%v toolStop=%v msgStop=%v\nraw:\n%s",
			sawMsgStart, sawThinkDelta, sawSigDelta, sawInputJSON, sawToolStop, sawMsgStop, rawSSE1)
	}
	if collectedSig == "" || collectedArgs.String() != `{"command":"make test"}` {
		t.Fatalf("unexpected signature=%q or tool input JSON=%q", collectedSig, collectedArgs.String())
	}

	// 3. Round 2 Non-Streaming replay on /v1/v1/messages (tolerating base_url=/v1) with thinking + tool_use + tool_result(is_error:true)
	turn2Payload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 4096,
		"stream":     false,
		"messages": []any{
			map[string]any{"role": "user", "content": "Run make test"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "先检查 Makefile 编译目标…", "signature": collectedSig},
					map[string]any{"type": "tool_use", "id": "toolu_cc_01", "name": "Bash", "input": map[string]any{"command": "make test"}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_cc_01",
						"is_error":    true,
						"content":     "make: *** No rule to make target 'test'. Stop.",
					},
				},
			},
		},
	})
	mReq2, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/v1/messages", bytes.NewReader(turn2Payload))
	mReq2.Header.Set("x-api-key", apiKey)
	mReq2.Header.Set("Content-Type", "application/json")
	mResp2, err := http.DefaultClient.Do(mReq2)
	if err != nil {
		t.Fatalf("POST /v1/v1/messages turn 2 failed: %v", err)
	}
	var mOut2 map[string]any
	_ = json.NewDecoder(mResp2.Body).Decode(&mOut2)
	mResp2.Body.Close()
	if mResp2.StatusCode != http.StatusOK || mOut2["type"] != "message" || mOut2["stop_reason"] != "end_turn" {
		t.Fatalf("expected 200 end_turn message on /v1/v1/messages, got status=%d body=%+v", mResp2.StatusCode, mOut2)
	}

	// 4. Verify claude-haiku-4-5 routes to DefaultFastModel ("deepseek-flash") with is_reasoning=false (:nothink)
	haikuPayload, _ := json.Marshal(map[string]any{
		"model":      "claude-haiku-4-5-20251001",
		"max_tokens": 256,
		"stream":     false,
		"messages": []any{
			map[string]any{"role": "user", "content": "Generate a 4-word conversation title"},
		},
	})
	hReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", bytes.NewReader(haikuPayload))
	hReq.Header.Set("x-api-key", apiKey)
	hReq.Header.Set("Content-Type", "application/json")
	hResp, err := http.DefaultClient.Do(hReq)
	if err != nil {
		t.Fatalf("haiku request failed: %v", err)
	}
	hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || hResp.Header.Get("X-FluxGate-Routed-Model") != "deepseek-flash" {
		t.Fatalf("expected haiku routed to deepseek-flash, got status=%d hdr=%q", hResp.StatusCode, hResp.Header.Get("X-FluxGate-Routed-Model"))
	}

	// 5. Update routing via POST /admin/api/routing, verify persistence in GET /admin/api/state & live custom alias routing + anthropic admin probe
	routeUpdateBody, _ := json.Marshal(map[string]any{
		"defaultProModel":          "glm-5.4",
		"defaultFastModel":         "glm-5.3-flash",
		"fastModelDisableThinking": false,
		"customAliases": map[string]any{
			"my-architect": "qwen4-max:high",
		},
	})
	ruReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/admin/api/routing", bytes.NewReader(routeUpdateBody))
	ruReq.Host = "127.0.0.1:4022"
	ruReq.Header.Set("Authorization", "Bearer "+st.AdminToken())
	ruReq.Header.Set("Content-Type", "application/json")
	ruResp, err := http.DefaultClient.Do(ruReq)
	if err != nil {
		t.Fatalf("POST /admin/api/routing err: %v", err)
	}
	ruResp.Body.Close()
	if ruResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /admin/api/routing, got %d", ruResp.StatusCode)
	}

	stReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/admin/api/state", nil)
	stReq.Host = "127.0.0.1:4022"
	stReq.Header.Set("Authorization", "Bearer "+st.AdminToken())
	stResp, err := http.DefaultClient.Do(stReq)
	if err != nil {
		t.Fatalf("GET /admin/api/state err: %v", err)
	}
	var stJSON map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&stJSON)
	stResp.Body.Close()
	rtMap, _ := stJSON["routing"].(map[string]any)
	if rtMap["defaultProModel"] != "glm-5.4" || rtMap["defaultFastModel"] != "glm-5.3-flash" || rtMap["fastModelDisableThinking"] != false {
		t.Fatalf("expected updated routing persisted in /admin/api/state, got %+v", rtMap)
	}

	// Call custom alias "my-architect" on /v1/chat/completions + admin probe with protocol=="anthropic"
	aliasBody, _ := json.Marshal(map[string]any{
		"model":    "my-architect",
		"stream":   false,
		"messages": []map[string]string{{"role": "user", "content": "alias test"}},
	})
	aliasReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(aliasBody))
	aliasReq.Header.Set("x-api-key", apiKey)
	aliasResp, err := http.DefaultClient.Do(aliasReq)
	if err != nil {
		t.Fatalf("alias chat err: %v", err)
	}
	aliasResp.Body.Close()
	if aliasResp.StatusCode != http.StatusOK || aliasResp.Header.Get("X-FluxGate-Routed-Model") != "qwen4-max" {
		t.Fatalf("expected my-architect routed to qwen4-max, got status=%d hdr=%q", aliasResp.StatusCode, aliasResp.Header.Get("X-FluxGate-Routed-Model"))
	}

	anthProbeBody, _ := json.Marshal(map[string]any{
		"model":            "claude-opus-4-6",
		"protocol":         "anthropic",
		"reasoning_effort": "high",
		"prompt":           "anthropic probe",
	})
	apReq, _ := http.NewRequest(http.MethodPost, gw.URL+"/admin/api/test", bytes.NewReader(anthProbeBody))
	apReq.Host = "127.0.0.1:4022"
	apReq.Header.Set("Authorization", "Bearer "+st.AdminToken())
	apReq.Header.Set("Content-Type", "application/json")
	apResp, err := http.DefaultClient.Do(apReq)
	if err != nil {
		t.Fatalf("admin anthropic probe err: %v", err)
	}
	var apOut map[string]any
	_ = json.NewDecoder(apResp.Body).Decode(&apOut)
	apResp.Body.Close()
	if apResp.StatusCode != http.StatusOK || apOut["ok"] != true || apOut["protocol"] != "anthropic" || apOut["model"] != "glm-5.4" {
		t.Fatalf("expected anthropic probe routed to updated DefaultProModel glm-5.4, got %+v", apOut)
	}

	// Inspect captured upstream payloads
	mu.Lock()
	defer mu.Unlock()
	if len(captured) < 5 {
		t.Fatalf("expected >=5 upstream calls, got %d", len(captured))
	}
	// Call 1 (claude-sonnet-4-5 + budget 16000) -> qwork-advanced, is_reasoning=true, effort=high
	c1 := captured[0]
	mc1, _ := c1["model_config"].(map[string]any)
	p1, _ := c1["parameters"].(map[string]any)
	if c1["_x_model_key"] != "qwork-advanced" || mc1["is_reasoning"] != true || p1["reasoning_effort"] != "high" {
		t.Fatalf("unexpected Turn 1 upstream routing/thinking: key=%v mc=%+v params=%+v", c1["_x_model_key"], mc1, p1)
	}
	// Call 2 (Round 2 tool_result with is_error=true) -> verify [Tool Error] prefix & thinking preserved
	c2Msgs, _ := captured[1]["messages"].([]any)
	if len(c2Msgs) != 3 {
		t.Fatalf("expected 3 messages in Turn 2 upstream envelope, got %d", len(c2Msgs))
	}
	asst2, _ := c2Msgs[1].(map[string]any)
	tool2, _ := c2Msgs[2].(map[string]any)
	if asst2["reasoning_content"] != "先检查 Makefile 编译目标…" || !strings.HasPrefix(fmt.Sprint(tool2["content"]), "[Tool Error]\n") {
		t.Fatalf("expected replayed thinking + [Tool Error] tool content, got asst=%+v tool=%+v", asst2, tool2)
	}
	// Call 3 (claude-haiku-4-5) -> deepseek-flash with is_reasoning=false (:nothink)
	c3 := captured[2]
	mc3, _ := c3["model_config"].(map[string]any)
	if c3["_x_model_key"] != "deepseek-flash" || mc3["is_reasoning"] != false {
		t.Fatalf("expected haiku routed to deepseek-flash with is_reasoning=false, got key=%v mc=%+v", c3["_x_model_key"], mc3)
	}
	// Call 4 (custom alias my-architect -> qwen4-max:high) -> qwen4-max with is_reasoning=true, effort=high
	c4 := captured[3]
	mc4, _ := c4["model_config"].(map[string]any)
	p4, _ := c4["parameters"].(map[string]any)
	if c4["_x_model_key"] != "qwen4-max" || mc4["is_reasoning"] != true || p4["reasoning_effort"] != "high" {
		t.Fatalf("expected custom alias my-architect -> qwen4-max:high, got key=%v mc=%+v params=%+v", c4["_x_model_key"], mc4, p4)
	}

	// Verify RingLogger recorded Protocol=="anthropic"
	sawAnthropicLog := false
	for _, entry := range ring.Recent(20) {
		if entry.Protocol == "anthropic" {
			sawAnthropicLog = true
			break
		}
	}
	if !sawAnthropicLog {
		t.Fatalf("expected RingLogger to record Protocol=\"anthropic\"")
	}
}

func TestHalfOpenProbeReleaseOnClient400AndBootToken(t *testing.T) {
	var stage atomic.Int32
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := stage.Add(1)
		switch n {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
		case 2:
			// Client-side 400 during Half-Open probe must release probe lock without closing circuit
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request payload"}}`))
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				wrapUpstreamSSEChunk(`{"id":"probe-ok","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`) +
					wrapUpstreamSSEChunk(`[DONE]`),
			))
		}
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(t, mockUpstream.URL, func(c *config.Config) {
		c.ModelCooldown = 1 * time.Second
	})

	callChat := func() *http.Response {
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader([]byte(
			`{"model":"deepseek-flash","stream":false,"messages":[{"role":"user","content":"hi"}]}`,
		)))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}

	// 1. 429 opens the circuit
	r1 := callChat()
	if r1.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on step 1, got %d", r1.StatusCode)
	}

	// Wait past 1s base cooldown so circuit transitions Open -> Half-Open
	time.Sleep(1150 * time.Millisecond)

	// 2. First half-open probe gets 400 -> must NOT close circuit
	r2 := callChat()
	if r2.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on step 2, got %d", r2.StatusCode)
	}
	if r2.Header.Get("X-FluxGate-Circuit") != "half-open-probe" {
		t.Fatalf("expected X-FluxGate-Circuit=half-open-probe on step 2, got %q", r2.Header.Get("X-FluxGate-Circuit"))
	}

	// 3. Subsequent request must STILL enter as a half-open probe (and now close it on 200)
	r3 := callChat()
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on step 3, got %d", r3.StatusCode)
	}
	if r3.Header.Get("X-FluxGate-Circuit") != "half-open-probe" {
		t.Fatalf("expected step 3 to still be admitted as half-open-probe, got %q", r3.Header.Get("X-FluxGate-Circuit"))
	}

	// 4. Circuit is now Closed -> no half-open header
	r4 := callChat()
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on step 4, got %d", r4.StatusCode)
	}
	if got := r4.Header.Get("X-FluxGate-Circuit"); got != "" {
		t.Fatalf("expected closed circuit header empty on step 4, got %q", got)
	}
}

func BenchmarkEndToEndSSEProxyOverhead(b *testing.B) {
	ssePayload := []byte(
		wrapUpstreamSSEChunk(`{"id":"b-1","choices":[{"index":0,"delta":{"content":"hello "}}]}`) +
			wrapUpstreamSSEChunk(`{"id":"b-1","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":"stop"}]}`) +
			wrapUpstreamSSEChunk(`[DONE]`),
	)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(ssePayload)
	}))
	defer mockUpstream.Close()

	gw, apiKey, _, _ := setupTestGateway(b, mockUpstream.URL, nil)
	reqPayload := []byte(`{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"bench"}]}`)
	httpClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConnsPerHost: 64,
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(reqPayload))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			resp, err := httpClient.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b.Fatalf("status %d", resp.StatusCode)
			}
		}
	})
}
