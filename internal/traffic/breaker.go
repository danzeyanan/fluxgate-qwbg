package traffic

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

type BreakerState string

const (
	StateClosed   BreakerState = "closed"
	StateOpen     BreakerState = "open"
	StateHalfOpen BreakerState = "half_open"
)

type BreakerSnapshot struct {
	Model             string       `json:"model"`
	State             BreakerState `json:"state"`
	ConsecutiveErrors int          `json:"consecutiveErrors"`
	Trips             int          `json:"trips"`
	WaitSec           int          `json:"waitSec"`
	LastReason        string       `json:"lastReason,omitempty"`
}

type modelCircuit struct {
	state             BreakerState
	consecutiveErrors int
	trips             int
	openUntil         time.Time
	probeInFlight     bool
	lastReason        string
}

// ModelBreaker implements a per-model 3-state Circuit Breaker (Closed -> Open -> Half-Open)
// with exponential backoff and jitter so a single rate-limited model never trips the entire account.
type ModelBreaker struct {
	baseCooldown time.Duration
	maxCooldown  time.Duration
	nowFunc      func() time.Time
	jitter       bool

	mu       sync.Mutex
	circuits map[string]*modelCircuit
}

func NewModelBreaker(baseCooldown time.Duration, nowFunc func() time.Time) *ModelBreaker {
	if baseCooldown <= 0 {
		baseCooldown = 60 * time.Second
	}
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &ModelBreaker{
		baseCooldown: baseCooldown,
		maxCooldown:  5 * time.Minute,
		nowFunc:      nowFunc,
		jitter:       true,
		circuits:     make(map[string]*modelCircuit),
	}
}

// Allow checks whether a request to model may proceed.
// Returns (true, false, 0, "") in Closed state, (true, true, 0, "") for the single probe in Half-Open,
// or (false, false, waitSec, reason) when rejected in Open or busy Half-Open state.
func (b *ModelBreaker) Allow(model string) (allowed bool, isProbe bool, waitSec int, reason string) {
	if model == "" {
		return true, false, 0, ""
	}
	now := b.nowFunc()

	b.mu.Lock()
	defer b.mu.Unlock()

	c, ok := b.circuits[model]
	if !ok || c.state == StateClosed {
		return true, false, 0, ""
	}

	if c.state == StateOpen {
		if now.Before(c.openUntil) {
			rem := max(1, int((c.openUntil.Sub(now)+time.Second-1)/time.Second))
			return false, false, rem, c.lastReason
		}
		// Cooldown elapsed: transition Open -> Half-Open and admit single probe
		c.state = StateHalfOpen
		c.probeInFlight = true
		return true, true, 0, ""
	}

	// StateHalfOpen
	if !c.probeInFlight {
		c.probeInFlight = true
		return true, true, 0, ""
	}
	return false, false, 3, fmt.Sprintf("模型 %s 处于半开探活中，请稍后重试", model)
}

func (b *ModelBreaker) RecordSuccess(model string) {
	if model == "" {
		return
	}
	b.mu.Lock()
	if c, ok := b.circuits[model]; ok {
		c.state = StateClosed
		c.consecutiveErrors = 0
		c.trips = 0
		c.probeInFlight = false
		c.lastReason = ""
	}
	b.mu.Unlock()
}

// ReleaseProbe clears the in-flight probe lock while keeping the circuit in Half-Open.
// Used when a probe exits due to client cancel (499), client 4xx, or panic recovery.
func (b *ModelBreaker) ReleaseProbe(model string) {
	if model == "" {
		return
	}
	b.mu.Lock()
	if c, ok := b.circuits[model]; ok && c.state == StateHalfOpen {
		c.probeInFlight = false
	}
	b.mu.Unlock()
}

// RecordFailure updates circuit state on upstream 429 or 5xx errors.
// A 429 immediately trips the circuit; 5xx errors trip after 3 consecutive failures.
func (b *ModelBreaker) RecordFailure(model string, statusCode int, reason string) {
	if model == "" {
		return
	}
	now := b.nowFunc()

	b.mu.Lock()
	defer b.mu.Unlock()

	c, ok := b.circuits[model]
	if !ok {
		c = &modelCircuit{state: StateClosed}
		b.circuits[model] = c
	}

	c.consecutiveErrors++
	c.lastReason = reason

	shouldTrip := statusCode == 429 || c.state == StateHalfOpen || (statusCode >= 500 && c.consecutiveErrors >= 3)
	if !shouldTrip {
		c.probeInFlight = false
		return
	}

	c.trips++
	c.state = StateOpen
	c.probeInFlight = false

	shift := min(c.trips-1, 3)
	dur := min(b.baseCooldown*time.Duration(1<<shift), b.maxCooldown)
	if b.jitter && dur > 2*time.Second {
		// Apply ±10% jitter to desynchronize retry bursts
		delta := float64(dur) * 0.1 * (rand.Float64()*2 - 1)
		dur = time.Duration(float64(dur) + delta)
	}
	c.openUntil = now.Add(max(time.Second, dur))
}

func (b *ModelBreaker) Snapshot() []BreakerSnapshot {
	now := b.nowFunc()
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]BreakerSnapshot, 0, len(b.circuits))
	for model, c := range b.circuits {
		st := c.state
		wait := 0
		if st == StateOpen {
			if now.Before(c.openUntil) {
				wait = max(1, int((c.openUntil.Sub(now)+time.Second-1)/time.Second))
			} else {
				st = StateHalfOpen
			}
		}
		out = append(out, BreakerSnapshot{
			Model:             model,
			State:             st,
			ConsecutiveErrors: c.consecutiveErrors,
			Trips:             c.trips,
			WaitSec:           wait,
			LastReason:        c.lastReason,
		})
	}
	return out
}
