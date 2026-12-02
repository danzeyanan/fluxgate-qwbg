package wasm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func locateWasm(t testing.TB) string {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "..", "data", "qoder_auth_wasm_bg.wasm"),
		"/home/lanzao/tools/fluxgate/data/qoder_auth_wasm_bg.wasm",
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	t.Skip("qoder_auth_wasm_bg.wasm not found in data/; skipping live WASM test")
	return ""
}

func TestPoolPrepareInferConcurrent(t *testing.T) {
	wasmPath := locateWasm(t)
	ctx := context.Background()

	pool, err := NewPool(ctx, wasmPath, 4)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer pool.Close(ctx)

	in := InferSignInput{
		CosyVersion:      "2.0.2",
		UID:              "123456",
		Name:             "tester",
		Email:            "tester@example.com",
		AccessToken:      "dummy-access-token",
		MachineID:        "11111111-2222-4333-a444-555555555555",
		DataPolicyAgreed: false,
		Body:             `{"request_id":"req-1","messages":[{"role":"user","content":"hi"}]}`,
		ModelKey:         "deepseek-flash",
		Endpoint:         "https://gateway.qwenwork.cn",
	}

	const goroutines = 32
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)

	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := pool.PrepareInfer(ctx, in)
			if err != nil {
				errs <- err
				return
			}
			wantURL := "https://gateway.qwenwork.cn/algo/api/v2/service/pro/sse/agent_chat_generation?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"
			if out.URL != wantURL {
				errs <- os.ErrInvalid
				t.Errorf("unexpected URL: got %q, want %q", out.URL, wantURL)
				return
			}
			if !strings.HasPrefix(out.Headers["Authorization"], "Bearer COSY.") {
				errs <- os.ErrInvalid
				t.Errorf("unexpected Authorization header: %q", out.Headers["Authorization"])
				return
			}
			if out.Headers["Cosy-Key"] == "" || out.Headers["Cosy-User"] != "123456" {
				errs <- os.ErrInvalid
				t.Errorf("missing Cosy headers: %+v", out.Headers)
				return
			}
			if len(out.Body) != 88 {
				errs <- os.ErrInvalid
				t.Errorf("unexpected encoded body length: got %d, want 88 (%q)", len(out.Body), out.Body)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent signing error: %v", err)
	}
}

func BenchmarkPoolPrepareInfer(b *testing.B) {
	wasmPath := locateWasm(b)
	ctx := context.Background()

	pool, err := NewPool(ctx, wasmPath, 4)
	if err != nil {
		b.Fatalf("NewPool failed: %v", err)
	}
	defer pool.Close(ctx)

	in := InferSignInput{
		CosyVersion: "2.0.2",
		UID:         "123456",
		Name:        "tester",
		Email:       "tester@example.com",
		AccessToken: "dummy-access-token",
		MachineID:   "11111111-2222-4333-a444-555555555555",
		Body:        `{"request_id":"req-1","messages":[{"role":"user","content":"benchmark test payload"}]}`,
		ModelKey:    "deepseek-flash",
		Endpoint:    "https://gateway.qwenwork.cn",
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := pool.PrepareInfer(ctx, in); err != nil {
				b.Fatal(err)
			}
		}
	})
}
