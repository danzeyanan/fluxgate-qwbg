package traffic

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestModelBreakerThreeStateTransitionsAndIsolation(t *testing.T) {
	now := time.Now()
	cb := NewModelBreaker(10*time.Second, func() time.Time { return now })
	cb.jitter = false

	// 429 on deepseek-flash trips it into Open, while qwen4-max stays Closed
	cb.RecordFailure("deepseek-flash", 429, "rate limited")

	if ok, _, wait, _ := cb.Allow("deepseek-flash"); ok || wait != 10 {
		t.Fatalf("expected deepseek-flash Open with 10s wait, got ok=%v wait=%d", ok, wait)
	}
	if ok, _, _, _ := cb.Allow("qwen4-max"); !ok {
		t.Fatalf("expected qwen4-max isolated and Closed")
	}

	// Advance clock past cooldown -> transitions to Half-Open and admits ONLY 1 probe
	now = now.Add(11 * time.Second)
	ok1, probe1, _, _ := cb.Allow("deepseek-flash")
	ok2, _, _, _ := cb.Allow("deepseek-flash")
	if !ok1 || !probe1 {
		t.Fatalf("expected first request in Half-Open admitted as probe")
	}
	if ok2 {
		t.Fatalf("expected concurrent request during Half-Open probe rejected")
	}

	// Failed probe re-opens circuit with doubled exponential backoff (20s)
	cb.RecordFailure("deepseek-flash", 429, "still rate limited")
	if ok, _, wait, _ := cb.Allow("deepseek-flash"); ok || wait != 20 {
		t.Fatalf("expected doubled 20s backoff, got ok=%v wait=%d", ok, wait)
	}

	// Advance past 20s -> probe succeeds -> resets back to Closed
	now = now.Add(21 * time.Second)
	if ok, probe, _, _ := cb.Allow("deepseek-flash"); !ok || !probe {
		t.Fatalf("expected probe allowed after 20s")
	}
	cb.RecordSuccess("deepseek-flash")
	if ok, probe, _, _ := cb.Allow("deepseek-flash"); !ok || probe {
		t.Fatalf("expected circuit fully Closed after successful probe")
	}
}

func TestModelBreakerReleaseProbeKeepsHalfOpen(t *testing.T) {
	now := time.Now()
	cb := NewModelBreaker(10*time.Second, func() time.Time { return now })
	cb.jitter = false

	cb.RecordFailure("qwen3.8max", 429, "rate limited")
	now = now.Add(11 * time.Second)

	// Acquire half-open probe lock
	ok, probe, _, _ := cb.Allow("qwen3.8max")
	if !ok || !probe {
		t.Fatalf("expected half-open probe admitted")
	}
	// Concurrent caller must be blocked while probe is in flight
	if ok2, _, _, _ := cb.Allow("qwen3.8max"); ok2 {
		t.Fatalf("expected second concurrent caller blocked during in-flight probe")
	}

	// Client cancel / 4xx releases the lock WITHOUT closing the circuit
	cb.ReleaseProbe("qwen3.8max")

	// Next caller must still be admitted as a half-open probe (isProbe=true), not closed traffic
	ok3, probe3, _, _ := cb.Allow("qwen3.8max")
	if !ok3 || !probe3 {
		t.Fatalf("expected subsequent request after ReleaseProbe to remain half-open probe, got ok=%v isProbe=%v", ok3, probe3)
	}
	// Only real upstream success transitions Half-Open -> Closed
	cb.RecordSuccess("qwen3.8max")
	if ok4, probe4, _, _ := cb.Allow("qwen3.8max"); !ok4 || probe4 {
		t.Fatalf("expected Closed state after RecordSuccess, got ok=%v isProbe=%v", ok4, probe4)
	}
}

func TestSingleflightCoalescesConcurrentRefresh(t *testing.T) {
	sf := NewSingleflight[string]()
	var upstreamCalls atomic.Int32
	var wg sync.WaitGroup

	const callers = 50
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			tok, _, err := sf.Do("refresh", func() (string, error) {
				upstreamCalls.Add(1)
				time.Sleep(30 * time.Millisecond)
				return "fresh-token-xyz", nil
			})
			if err != nil || tok != "fresh-token-xyz" {
				t.Errorf("unexpected result: tok=%q err=%v", tok, err)
			}
		}()
	}
	wg.Wait()

	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 upstream refresh call, got %d", got)
	}
	if sf.SharedCount() == 0 {
		t.Fatalf("expected shared calls > 0")
	}
}

func TestTokenBucketBurstAndRefill(t *testing.T) {
	rl := NewTokenBucketLimiter(10, 3)
	for i := range 3 {
		if ok, _, _ := rl.Allow("k1"); !ok {
			t.Fatalf("expected burst request %d allowed", i)
		}
	}
	if ok, _, retry := rl.Allow("k1"); ok || retry < 1 {
		t.Fatalf("expected 4th burst request throttled, got ok=%v retry=%d", ok, retry)
	}
	time.Sleep(110 * time.Millisecond)
	if ok, _, _ := rl.Allow("k1"); !ok {
		t.Fatalf("expected token refilled after 110ms at 10 RPS")
	}
}
