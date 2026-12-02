package telemetry

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/traffic"
)

type HourlyBucket struct {
	TS    int64 `json:"t"`
	Total int   `json:"n"`
	Err   int   `json:"err"`
	AvgMs int64 `json:"avgMs"`
}

type StatsSummary struct {
	TotalRequests     uint64                         `json:"totalRequests"`
	TotalErrors       uint64                         `json:"totalErrors"`
	ActiveStreams     int64                          `json:"activeStreams"`
	HeartbeatsSent    uint64                         `json:"heartbeatsSent"`
	RateLimited       uint64                         `json:"rateLimited"`
	SingleflightSaved uint64                         `json:"singleflightSaved"`
	P50Ms             int64                          `json:"p50Ms"`
	P95Ms             int64                          `json:"p95Ms"`
	P99Ms             int64                          `json:"p99Ms"`
	SuccessRate       float64                        `json:"successRate"`
	ConnPool          netx.ConnPoolStats             `json:"connPool"`
	DNS               netx.DNSStats                  `json:"dns"`
	Breakers          []traffic.BreakerSnapshot      `json:"breakers"`
	Latencies         []traffic.ModelLatencySnapshot `json:"latencies"`
	Hourly            []HourlyBucket                 `json:"hourly"`
}

// Metrics tracks atomic runtime counters and formats standard Prometheus exposition text.
type Metrics struct {
	TotalRequests  atomic.Uint64
	TotalErrors    atomic.Uint64
	ActiveStreams  atomic.Int64
	HeartbeatsSent atomic.Uint64
	RateLimited    atomic.Uint64
}

func (m *Metrics) BuildSummary(
	ring *RingLogger,
	poolStats netx.ConnPoolStats,
	dnsStats netx.DNSStats,
	breakers []traffic.BreakerSnapshot,
	latencies []traffic.ModelLatencySnapshot,
	sfSaved uint64,
) StatsSummary {
	total := m.TotalRequests.Load()
	errs := m.TotalErrors.Load()
	rate := 1.0
	if total > 0 {
		rate = float64(total-errs) / float64(total)
	}

	entries := ring.AllChronological()
	nowMs := time.Now().UnixMilli()
	hourStart := nowMs - (nowMs % 3600_000)

	type bucketAcc struct {
		n     int
		err   int
		msSum int64
	}
	bmap := make(map[int64]*bucketAcc, 24)
	hours := make([]int64, 24)
	for i := range 24 {
		h := hourStart - int64(23-i)*3600_000
		hours[i] = h
		bmap[h] = &bucketAcc{}
	}

	durations := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.Type != "chat" && e.Type != "chat_error" {
			continue
		}
		if e.Ms > 0 {
			durations = append(durations, e.Ms)
		}
		hb := e.TS - (e.TS % 3600_000)
		if acc, ok := bmap[hb]; ok {
			acc.n++
			if e.Type == "chat_error" {
				acc.err++
			}
			acc.msSum += e.Ms
		}
	}

	slices.Sort(durations)
	pct := func(p float64) int64 {
		if len(durations) == 0 {
			return 0
		}
		idx := min(len(durations)-1, int(float64(len(durations))*p))
		return durations[idx]
	}

	hourly := make([]HourlyBucket, 24)
	for i, h := range hours {
		acc := bmap[h]
		avg := int64(0)
		if acc.n > 0 {
			avg = acc.msSum / int64(acc.n)
		}
		hourly[i] = HourlyBucket{TS: h, Total: acc.n, Err: acc.err, AvgMs: avg}
	}

	return StatsSummary{
		TotalRequests:     total,
		TotalErrors:       errs,
		ActiveStreams:     m.ActiveStreams.Load(),
		HeartbeatsSent:    m.HeartbeatsSent.Load(),
		RateLimited:       m.RateLimited.Load(),
		SingleflightSaved: sfSaved,
		P50Ms:             pct(0.50),
		P95Ms:             pct(0.95),
		P99Ms:             pct(0.99),
		SuccessRate:       rate,
		ConnPool:          poolStats,
		DNS:               dnsStats,
		Breakers:          breakers,
		Latencies:         latencies,
		Hourly:            hourly,
	}
}

// RenderPrometheus outputs zero-dependency Prometheus text format metrics.
func (m *Metrics) RenderPrometheus(
	poolStats netx.ConnPoolStats,
	dnsStats netx.DNSStats,
	breakers []traffic.BreakerSnapshot,
	latencies []traffic.ModelLatencySnapshot,
	wasmCalls uint64,
	sfSaved uint64,
) string {
	var b strings.Builder
	w := func(format string, args ...any) {
		fmt.Fprintf(&b, format+"\n", args...)
	}

	w("# HELP fluxgate_requests_total Total inference requests handled.")
	w("# TYPE fluxgate_requests_total counter")
	w("fluxgate_requests_total %d", m.TotalRequests.Load())

	w("# HELP fluxgate_errors_total Total failed inference requests.")
	w("# TYPE fluxgate_errors_total counter")
	w("fluxgate_errors_total %d", m.TotalErrors.Load())

	w("# HELP fluxgate_active_streams Currently active SSE streams.")
	w("# TYPE fluxgate_active_streams gauge")
	w("fluxgate_active_streams %d", m.ActiveStreams.Load())

	w("# HELP fluxgate_sse_heartbeats_total Total Phase-2 adaptive SSE keepalive frames sent.")
	w("# TYPE fluxgate_sse_heartbeats_total counter")
	w("fluxgate_sse_heartbeats_total %d", m.HeartbeatsSent.Load())

	w("# HELP fluxgate_ratelimited_total Downstream requests throttled by token bucket.")
	w("# TYPE fluxgate_ratelimited_total counter")
	w("fluxgate_ratelimited_total %d", m.RateLimited.Load())

	w("# HELP fluxgate_upstream_conn_total Upstream HTTP connections by reuse state.")
	w("# TYPE fluxgate_upstream_conn_total counter")
	w("fluxgate_upstream_conn_total{reused=\"true\"} %d", poolStats.Reused)
	w("fluxgate_upstream_conn_total{reused=\"false\"} %d", poolStats.Fresh)

	w("# HELP fluxgate_dns_lookups_total User-space DNS cache lookups.")
	w("# TYPE fluxgate_dns_lookups_total counter")
	w("fluxgate_dns_lookups_total{result=\"hit\"} %d", dnsStats.Hits)
	w("fluxgate_dns_lookups_total{result=\"miss\"} %d", dnsStats.Misses)
	w("fluxgate_dns_lookups_total{result=\"deduped\"} %d", dnsStats.Deduped)
	w("fluxgate_dns_lookups_total{result=\"stale_fallback\"} %d", dnsStats.StaleFallbacks)

	w("# HELP fluxgate_wasm_sign_calls_total Total native wazero AOT request signatures.")
	w("# TYPE fluxgate_wasm_sign_calls_total counter")
	w("fluxgate_wasm_sign_calls_total %d", wasmCalls)

	w("# HELP fluxgate_singleflight_coalesced_total Concurrent auth refreshes deduplicated.")
	w("# TYPE fluxgate_singleflight_coalesced_total counter")
	w("fluxgate_singleflight_coalesced_total %d", sfSaved)

	w("# HELP fluxgate_model_ewma_ttft_ms Smoothed EWMA Time-To-First-Token per model.")
	w("# TYPE fluxgate_model_ewma_ttft_ms gauge")
	for _, l := range latencies {
		w("fluxgate_model_ewma_ttft_ms{model=%q} %.2f", l.Model, l.EWMA_TTFTMs)
	}

	w("# HELP fluxgate_model_breaker_state Circuit breaker state (0=closed, 1=half_open, 2=open).")
	w("# TYPE fluxgate_model_breaker_state gauge")
	for _, cb := range breakers {
		val := 0
		switch cb.State {
		case traffic.StateHalfOpen:
			val = 1
		case traffic.StateOpen:
			val = 2
		}
		w("fluxgate_model_breaker_state{model=%q} %d", cb.Model, val)
	}

	return b.String()
}
