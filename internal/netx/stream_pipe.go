package netx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	ErrHeaderTimeout     = errors.New("upstream_header_timeout")
	ErrStreamIdleTimeout = errors.New("stream_idle_timeout")
	ErrClientCanceled    = errors.New("client_canceled")
)

// StreamChunk represents a decoded SSE JSON chunk ready to write downstream.
type StreamChunk struct {
	Event      string // Optional SSE event type (when non-empty, writes "event: <Event>\n" before "data: ")
	Payload    []byte // Encoded JSON bytes of the SSE frame payload
	Meaningful bool   // True if chunk carries content, reasoning, refusal, tool_calls, or finish_reason
	Err        error
}

// StreamPipeConfig configures the two-stage adaptive SSE keepalive state machine and backpressure bounds.
type StreamPipeConfig struct {
	HeaderTimeout       time.Duration // Overall deadline for first meaningful token (e.g. 180s)
	EarlyKeepaliveDelay time.Duration // Phase 1 -> Phase 2 threshold (e.g. 15s)
	KeepaliveInterval   time.Duration // Phase 2 heartbeat interval (e.g. 15s)
	StreamIdleTimeout   time.Duration // Max silence between chunks in Phase 3 (e.g. 120s)
	WriteTimeout        time.Duration // Per-write deadline protecting against permanently wedged sockets (e.g. 60s)
	ChannelBuffer       int           // Bounded channel depth enforcing upstream backpressure (default 8)
	SuppressDoneMarker  bool          // When true, omit "data: [DONE]\n\n" on stream completion and error close
	FormatErrorChunks   func(err error) []StreamChunk
	ExtraHeaders        map[string]string
}

type StreamOutcome struct {
	HeadersCommitted bool
	ChunksSent       int
	HeartbeatsSent   int
	TTFT             time.Duration
}

// PumpSSE executes the two-stage adaptive SSE state machine with bounded-channel backpressure:
//
//   - Phase 1 (Buffering, 0 .. EarlyKeepaliveDelay):
//     Buffers initial prelude frames without committing HTTP 200 headers so fast upstream
//     401/429/quota errors still return genuine HTTP error status codes.
//   - Phase 2 (KeepaliveThinking, EarlyKeepaliveDelay .. HeaderTimeout):
//     If upstream is still deep-thinking past EarlyKeepaliveDelay, commits HTTP 200 text/event-stream
//     and emits ": fluxgate-keepalive\n\n" every KeepaliveInterval to keep Nginx/CDN/NAT alive.
//   - Phase 3 (Streaming):
//     Streams chunks with per-write backpressure (when client rwnd stalls, w.Write blocks ->
//     bounded channel fills -> producer stops reading upstream TCP/HTTP2 body) and idle detection.
func PumpSSE(
	clientCtx context.Context,
	cancelUpstream context.CancelFunc,
	w http.ResponseWriter,
	cfg StreamPipeConfig,
	produce func(ctx context.Context, out chan<- StreamChunk),
	formatErrPayload func(err error) []byte,
) (StreamOutcome, error) {
	var outcome StreamOutcome
	start := time.Now()

	if cfg.HeaderTimeout <= 0 {
		cfg.HeaderTimeout = 180 * time.Second
	}
	if cfg.EarlyKeepaliveDelay <= 0 {
		cfg.EarlyKeepaliveDelay = 15 * time.Second
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = 15 * time.Second
	}
	if cfg.StreamIdleTimeout <= 0 {
		cfg.StreamIdleTimeout = 120 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 90 * time.Second
	}
	if cfg.ChannelBuffer <= 0 {
		cfg.ChannelBuffer = 8
	}

	flusher, canFlush := w.(http.Flusher)
	rc := http.NewResponseController(w)

	pipeCtx, stopPipe := context.WithCancel(clientCtx)
	defer func() {
		stopPipe()
		if cancelUpstream != nil {
			cancelUpstream()
		}
	}()

	ch := make(chan StreamChunk, cfg.ChannelBuffer)
	go func() {
		defer close(ch)
		produce(pipeCtx, ch)
	}()

	commitHeaders := func(keepaliveTriggered bool) {
		if outcome.HeadersCommitted {
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/event-stream; charset=utf-8")
		h.Set("Cache-Control", "no-cache, no-transform")
		h.Set("Connection", "keep-alive")
		h.Set("X-Accel-Buffering", "no")
		if keepaliveTriggered {
			h.Set("X-FluxGate-Keepalive", "active")
		}
		for k, v := range cfg.ExtraHeaders {
			h.Set(k, v)
		}
		w.WriteHeader(http.StatusOK)
		outcome.HeadersCommitted = true
	}

	writeBytes := func(b []byte) error {
		_ = rc.SetWriteDeadline(time.Now().Add(cfg.WriteTimeout))
		if _, err := w.Write(b); err != nil {
			return err
		}
		if canFlush {
			flusher.Flush()
		}
		return nil
	}

	writeFrame := func(event string, payload []byte) error {
		extra := 8
		if event != "" {
			extra += 8 + len(event)
		}
		frame := make([]byte, 0, len(payload)+extra)
		if event != "" {
			frame = append(frame, "event: "...)
			frame = append(frame, event...)
			frame = append(frame, '\n')
		}
		frame = append(frame, "data: "...)
		frame = append(frame, payload...)
		frame = append(frame, '\n', '\n')
		return writeBytes(frame)
	}

	var prelude []StreamChunk

	writeErrorAndClose := func(err error) {
		if len(prelude) > 0 {
			for _, p := range prelude {
				_ = writeFrame(p.Event, p.Payload)
			}
			prelude = nil
		}
		if cfg.FormatErrorChunks != nil {
			for _, ec := range cfg.FormatErrorChunks(err) {
				_ = writeFrame(ec.Event, ec.Payload)
			}
		} else {
			var errBytes []byte
			if formatErrPayload != nil {
				errBytes = formatErrPayload(err)
			} else {
				raw, _ := json.Marshal(map[string]any{
					"error": map[string]any{"message": err.Error(), "type": "upstream_error"},
				})
				errBytes = raw
			}
			_ = writeFrame("", errBytes)
		}
		if !cfg.SuppressDoneMarker {
			_ = writeBytes([]byte("data: [DONE]\n\n"))
		}
	}

	headerTimer := time.NewTimer(cfg.HeaderTimeout)
	defer headerTimer.Stop()

	earlyTimer := time.NewTimer(cfg.EarlyKeepaliveDelay)
	defer earlyTimer.Stop()

	var keepaliveTicker *time.Ticker
	var keepaliveCh <-chan time.Time
	defer func() {
		if keepaliveTicker != nil {
			keepaliveTicker.Stop()
		}
	}()

	meaningfulSeen := false

	// Phase 1 & Phase 2: Waiting for first meaningful chunk
	for !meaningfulSeen {
		select {
		case <-clientCtx.Done():
			return outcome, fmt.Errorf("%w: %v", ErrClientCanceled, clientCtx.Err())

		case <-headerTimer.C:
			err := fmt.Errorf("%w: 上游 %ds 未返回首个有效 Token", ErrHeaderTimeout, int(cfg.HeaderTimeout.Seconds()))
			if outcome.HeadersCommitted {
				writeErrorAndClose(err)
			}
			return outcome, err

		case <-earlyTimer.C:
			if !outcome.HeadersCommitted {
				commitHeaders(true)
				if err := writeBytes([]byte(": fluxgate-keepalive\n\n")); err != nil {
					return outcome, err
				}
				outcome.HeartbeatsSent++
				keepaliveTicker = time.NewTicker(cfg.KeepaliveInterval)
				keepaliveCh = keepaliveTicker.C
			}

		case <-keepaliveCh:
			if err := writeBytes([]byte(": fluxgate-keepalive\n\n")); err != nil {
				return outcome, err
			}
			outcome.HeartbeatsSent++

		case item, ok := <-ch:
			if !ok {
				err := errors.New("上游没有返回有效模型内容")
				if outcome.HeadersCommitted {
					writeErrorAndClose(err)
				}
				return outcome, err
			}
			if item.Err != nil {
				if outcome.HeadersCommitted {
					writeErrorAndClose(item.Err)
				}
				return outcome, item.Err
			}
			prelude = append(prelude, item)
			if len(prelude) > 32 && !item.Meaningful {
				err := errors.New("上游返回了过多无内容控制帧")
				if outcome.HeadersCommitted {
					writeErrorAndClose(err)
				}
				return outcome, err
			}
			if item.Meaningful {
				meaningfulSeen = true
				outcome.TTFT = time.Since(start)
			}
		}
	}

	// Transition to Phase 3: Stop pre-token timers, commit HTTP 200 if still in Phase 1, flush prelude
	headerTimer.Stop()
	earlyTimer.Stop()
	if keepaliveTicker != nil {
		keepaliveTicker.Stop()
	}

	commitHeaders(false)
	for _, p := range prelude {
		if err := writeFrame(p.Event, p.Payload); err != nil {
			return outcome, err
		}
		if p.Meaningful {
			outcome.ChunksSent++
		}
	}
	prelude = nil

	idleTimer := time.NewTimer(cfg.StreamIdleTimeout)
	defer idleTimer.Stop()

	for {
		select {
		case <-clientCtx.Done():
			return outcome, fmt.Errorf("%w: %v", ErrClientCanceled, clientCtx.Err())

		case <-idleTimer.C:
			err := fmt.Errorf("%w: 流式传输空闲超过 %ds", ErrStreamIdleTimeout, int(cfg.StreamIdleTimeout.Seconds()))
			writeErrorAndClose(err)
			return outcome, err

		case item, ok := <-ch:
			if !ok {
				if !cfg.SuppressDoneMarker {
					if err := writeBytes([]byte("data: [DONE]\n\n")); err != nil {
						return outcome, err
					}
				}
				_ = rc.SetWriteDeadline(time.Time{})
				return outcome, nil
			}
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(cfg.StreamIdleTimeout)

			if item.Err != nil {
				writeErrorAndClose(item.Err)
				return outcome, item.Err
			}
			if err := writeFrame(item.Event, item.Payload); err != nil {
				return outcome, err
			}
			if item.Meaningful {
				outcome.ChunksSent++
			}
		}
	}
}
