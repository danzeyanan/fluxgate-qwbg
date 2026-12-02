package netx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// trickleReader simulates extreme TCP fragmentation by returning 1..step bytes per Read.
type trickleReader struct {
	data []byte
	pos  int
	step int
}

func (r *trickleReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	end := min(r.pos+r.step, len(r.data))
	n := copy(p, r.data[r.pos:end])
	r.pos += n
	return n, nil
}

func TestSSEScannerOneByteFragmentationUTF8(t *testing.T) {
	raw := ": comment-keepalive\r\n\r\n" +
		"event: message\r\n" +
		"data: {\"text\":\"你好，世界！🚀 计网粘包拆包测试\"}\r\n\r\n" +
		"data: line1\n" +
		"data: line2\n\n" +
		"data: [DONE]"

	scanner := NewSSEScanner(&trickleReader{data: []byte(raw), step: 1}, 1024*1024)

	f1, err := scanner.Next()
	if err != nil {
		t.Fatalf("frame 1 err: %v", err)
	}
	if f1 != `{"text":"你好，世界！🚀 计网粘包拆包测试"}` {
		t.Fatalf("unexpected frame 1: %q", f1)
	}

	f2, err := scanner.Next()
	if err != nil {
		t.Fatalf("frame 2 err: %v", err)
	}
	if f2 != "line1\nline2" {
		t.Fatalf("unexpected frame 2: %q", f2)
	}

	f3, err := scanner.Next()
	if err != nil {
		t.Fatalf("frame 3 err: %v", err)
	}
	if f3 != "[DONE]" {
		t.Fatalf("unexpected frame 3: %q", f3)
	}

	if _, err := scanner.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func TestPumpSSEPhase1PreservesFastErrorBeforeHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	quotaErr := errors.New("429 insufficient quota")

	outcome, err := PumpSSE(
		context.Background(),
		nil,
		rec,
		StreamPipeConfig{
			HeaderTimeout:       2 * time.Second,
			EarlyKeepaliveDelay: 500 * time.Millisecond,
			KeepaliveInterval:   200 * time.Millisecond,
			StreamIdleTimeout:   1 * time.Second,
		},
		func(_ context.Context, out chan<- StreamChunk) {
			time.Sleep(20 * time.Millisecond)
			out <- StreamChunk{Err: quotaErr}
		},
		nil,
	)

	if !errors.Is(err, quotaErr) {
		t.Fatalf("expected quotaErr, got %v", err)
	}
	if outcome.HeadersCommitted {
		t.Fatalf("expected headers NOT committed on fast Phase 1 error")
	}
}

func TestPumpSSEPhase2AdaptiveKeepaliveOnDeepThinking(t *testing.T) {
	rec := httptest.NewRecorder()

	outcome, err := PumpSSE(
		context.Background(),
		nil,
		rec,
		StreamPipeConfig{
			HeaderTimeout:       2 * time.Second,
			EarlyKeepaliveDelay: 60 * time.Millisecond,
			KeepaliveInterval:   50 * time.Millisecond,
			StreamIdleTimeout:   1 * time.Second,
		},
		func(_ context.Context, out chan<- StreamChunk) {
			// Simulate deep reasoning exceeding EarlyKeepaliveDelay + 1 keepalive tick
			time.Sleep(135 * time.Millisecond)
			out <- StreamChunk{Payload: []byte(`{"choices":[{"delta":{"content":"42"}}]}`), Meaningful: true}
		},
		nil,
	)

	if err != nil {
		t.Fatalf("unexpected PumpSSE err: %v", err)
	}
	if !outcome.HeadersCommitted || outcome.HeartbeatsSent < 2 {
		t.Fatalf("expected >=2 keepalive heartbeats, got %+v", outcome)
	}
	body := rec.Body.String()
	if !strings.Contains(body, ": fluxgate-keepalive\n\n") {
		t.Fatalf("missing keepalive comment in response body: %q", body)
	}
	if !strings.Contains(body, `data: {"choices":[{"delta":{"content":"42"}}]}`) || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("unexpected SSE body: %q", body)
	}
	if rec.Header().Get("X-FluxGate-Keepalive") != "active" {
		t.Fatalf("expected X-FluxGate-Keepalive: active header")
	}
}

func BenchmarkSSEScannerThroughput(b *testing.B) {
	chunk := []byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello world\"}}]}\n\n")
	payload := bytes.Repeat(chunk, 128)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		sc := NewSSEScanner(bytes.NewReader(payload), DefaultMaxSSEEventBytes)
		for {
			_, err := sc.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
