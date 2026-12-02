package netx

import (
	"context"
	"crypto/tls"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// PhaseMetrics captures microsecond-grade L4/L7 waterfall latency breakdown for a single request.
type PhaseMetrics struct {
	StartedAt   time.Time `json:"startedAt"`
	WasmUs      int64     `json:"wasmUs"`
	DNSUs       int64     `json:"dnsUs"`
	DNSCached   bool      `json:"dnsCached"`
	TCPUs       int64     `json:"tcpUs"`
	TLSUs       int64     `json:"tlsUs"`
	TTFBUs      int64     `json:"ttfbUs"`      // Request written -> first HTTP response byte
	TTFTMs      int64     `json:"ttftMs"`      // Gateway start -> first meaningful model token
	TotalMs     int64     `json:"totalMs"`     // Gateway start -> stream completion
	TPOTMs      float64   `json:"tpotMs"`      // Average inter-token latency after TTFT
	Chunks      int       `json:"chunks"`      // Meaningful SSE delta chunks emitted
	Heartbeats  int       `json:"heartbeats"`  // Phase-2 SSE keepalive frames sent
	ConnReused  bool      `json:"connReused"`  // True when pooled HTTP/1.1 or HTTP/2 connection was reused
	Proto       string    `json:"proto"`       // Negotiated ALPN / HTTP protocol (e.g. "HTTP/2.0")
}

type traceCtxKey struct{}

// TraceTracker aggregates connection pool reuse statistics across all requests.
type TraceTracker struct {
	reusedConns atomic.Uint64
	freshConns  atomic.Uint64
}

type ConnPoolStats struct {
	Reused    uint64  `json:"reused"`
	Fresh     uint64  `json:"fresh"`
	ReuseRate float64 `json:"reuseRate"`
}

func (t *TraceTracker) Stats() ConnPoolStats {
	reused := t.reusedConns.Load()
	fresh := t.freshConns.Load()
	total := reused + fresh
	rate := 0.0
	if total > 0 {
		rate = float64(reused) / float64(total)
	}
	return ConnPoolStats{
		Reused:    reused,
		Fresh:     fresh,
		ReuseRate: rate,
	}
}

type liveTrace struct {
	metrics   PhaseMetrics
	dnsStart  time.Time
	tcpStart  time.Time
	tlsStart  time.Time
	wroteReq  time.Time
	tracker   *TraceTracker
	recorded  atomic.Bool
}

// WithRequestTrace attaches an httptrace.ClientTrace to ctx to measure DNS, TCP, TLS,
// connection reuse, and upstream TTFB with monotonic clock precision.
func WithRequestTrace(ctx context.Context, tracker *TraceTracker) (context.Context, *PhaseMetrics) {
	lt := &liveTrace{
		metrics: PhaseMetrics{StartedAt: time.Now()},
		tracker: tracker,
	}

	ct := &httptrace.ClientTrace{
		DNSStart: func(_ httptrace.DNSStartInfo) {
			lt.dnsStart = time.Now()
		},
		DNSDone: func(_ httptrace.DNSDoneInfo) {
			if !lt.dnsStart.IsZero() {
				lt.metrics.DNSUs = time.Since(lt.dnsStart).Microseconds()
			}
		},
		ConnectStart: func(_, _ string) {
			lt.tcpStart = time.Now()
		},
		ConnectDone: func(_, _ string, err error) {
			if err == nil && !lt.tcpStart.IsZero() {
				lt.metrics.TCPUs = time.Since(lt.tcpStart).Microseconds()
			}
		},
		TLSHandshakeStart: func() {
			lt.tlsStart = time.Now()
		},
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			if err == nil && !lt.tlsStart.IsZero() {
				lt.metrics.TLSUs = time.Since(lt.tlsStart).Microseconds()
				if cs.NegotiatedProtocol != "" {
					lt.metrics.Proto = cs.NegotiatedProtocol
				}
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			lt.metrics.ConnReused = info.Reused
			if lt.tracker != nil && lt.recorded.CompareAndSwap(false, true) {
				if info.Reused {
					lt.tracker.reusedConns.Add(1)
				} else {
					lt.tracker.freshConns.Add(1)
				}
			}
		},
		WroteRequest: func(_ httptrace.WroteRequestInfo) {
			lt.wroteReq = time.Now()
		},
		GotFirstResponseByte: func() {
			if !lt.wroteReq.IsZero() {
				lt.metrics.TTFBUs = time.Since(lt.wroteReq).Microseconds()
			}
		},
	}

	ctx = context.WithValue(ctx, traceCtxKey{}, lt)
	return httptrace.WithClientTrace(ctx, ct), &lt.metrics
}

func markTraceDNS(ctx context.Context, dur time.Duration, cached bool) {
	if lt, ok := ctx.Value(traceCtxKey{}).(*liveTrace); ok && lt != nil {
		lt.metrics.DNSUs = dur.Microseconds()
		lt.metrics.DNSCached = cached
	}
}
