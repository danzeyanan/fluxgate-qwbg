package traffic

import (
	"math"
	"sync"
	"time"
)

const defaultEWMAAlpha = 0.2 // Mirrors TCP SRTT smoothing factor

type ModelLatencySnapshot struct {
	Model       string  `json:"model"`
	EWMA_TTFTMs float64 `json:"ewmaTtftMs"`
	EWMA_TPOTMs float64 `json:"ewmaTpotMs"`
	Samples     uint64  `json:"samples"`
	Errors      uint64  `json:"errors"`
	UpdatedAt   int64   `json:"updatedAt"`
}

type ewmaNode struct {
	ttft      float64
	tpot      float64
	samples   uint64
	errors    uint64
	updatedAt int64
}

// EWMATracker maintains exponentially weighted moving averages of TTFT and TPOT per model.
type EWMATracker struct {
	alpha float64
	mu    sync.RWMutex
	nodes map[string]*ewmaNode
}

func NewEWMATracker(alpha float64) *EWMATracker {
	if alpha <= 0 || alpha > 1 {
		alpha = defaultEWMAAlpha
	}
	return &EWMATracker{
		alpha: alpha,
		nodes: make(map[string]*ewmaNode),
	}
}

func (t *EWMATracker) ObserveSuccess(model string, ttftMs float64, tpotMs float64) {
	if model == "" {
		return
	}
	now := time.Now().UnixMilli()
	t.mu.Lock()
	defer t.mu.Unlock()

	n, ok := t.nodes[model]
	if !ok {
		n = &ewmaNode{ttft: ttftMs, tpot: tpotMs, samples: 1, updatedAt: now}
		t.nodes[model] = n
		return
	}
	if n.samples == 0 {
		n.ttft = ttftMs
		n.tpot = tpotMs
	} else {
		n.ttft = t.alpha*ttftMs + (1-t.alpha)*n.ttft
		if tpotMs > 0 {
			if n.tpot == 0 {
				n.tpot = tpotMs
			} else {
				n.tpot = t.alpha*tpotMs + (1-t.alpha)*n.tpot
			}
		}
	}
	n.samples++
	n.updatedAt = now
}

func (t *EWMATracker) ObserveError(model string) {
	if model == "" {
		return
	}
	now := time.Now().UnixMilli()
	t.mu.Lock()
	n, ok := t.nodes[model]
	if !ok {
		n = &ewmaNode{}
		t.nodes[model] = n
	}
	n.errors++
	n.updatedAt = now
	t.mu.Unlock()
}

func (t *EWMATracker) Snapshot() []ModelLatencySnapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]ModelLatencySnapshot, 0, len(t.nodes))
	for model, n := range t.nodes {
		out = append(out, ModelLatencySnapshot{
			Model:       model,
			EWMA_TTFTMs: math.Round(n.ttft*10) / 10,
			EWMA_TPOTMs: math.Round(n.tpot*100) / 100,
			Samples:     n.samples,
			Errors:      n.errors,
			UpdatedAt:   n.updatedAt,
		})
	}
	return out
}
