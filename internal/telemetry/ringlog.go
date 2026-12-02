package telemetry

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
)

type LogEntry struct {
	TS       int64              `json:"ts"`
	Type     string             `json:"type"`               // "chat", "chat_error", "auth", "breaker"
	Protocol string             `json:"protocol,omitempty"` // "chat", "responses"
	KeyName  string             `json:"key,omitempty"`
	Account  string             `json:"account,omitempty"`
	Model    string             `json:"model,omitempty"`
	Stream   bool               `json:"stream,omitempty"`
	Status   int                `json:"status,omitempty"`
	Ms       int64              `json:"ms,omitempty"`
	Error    string             `json:"error,omitempty"`
	Phases   *netx.PhaseMetrics `json:"phases,omitempty"`
}

// RingLogger eliminates hot-path synchronous disk I/O by appending entries to a pre-allocated
// circular buffer in O(1) memory and flushing dirty batches asynchronously on a background ticker.
type RingLogger struct {
	logFile       string
	maxFileBytes  int64
	capacity      int
	flushInterval time.Duration

	mu      sync.RWMutex
	ring    []LogEntry
	head    int
	count   int
	pending []LogEntry

	stopCh chan struct{}
	doneCh chan struct{}
}

func NewRingLogger(dataDir string, capacity int, flushInterval time.Duration) *RingLogger {
	if capacity <= 0 {
		capacity = 2048
	}
	if flushInterval <= 0 {
		flushInterval = 2 * time.Second
	}
	_ = os.MkdirAll(dataDir, 0o700)
	rl := &RingLogger{
		logFile:       filepath.Join(dataDir, "logs.jsonl"),
		maxFileBytes:  2 * 1024 * 1024,
		capacity:      capacity,
		flushInterval: flushInterval,
		ring:          make([]LogEntry, capacity),
		pending:       make([]LogEntry, 0, 128),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	go rl.flushLoop()
	return rl
}

func (l *RingLogger) Record(e LogEntry) {
	if e.TS == 0 {
		e.TS = time.Now().UnixMilli()
	}
	l.mu.Lock()
	l.ring[l.head] = e
	l.head = (l.head + 1) % l.capacity
	if l.count < l.capacity {
		l.count++
	}
	l.pending = append(l.pending, e)
	l.mu.Unlock()
}

// Recent returns up to limit newest entries in reverse chronological order without touching disk.
func (l *RingLogger) Recent(limit int) []LogEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if limit <= 0 || limit > l.count {
		limit = l.count
	}
	out := make([]LogEntry, 0, limit)
	for i := range limit {
		idx := (l.head - 1 - i + l.capacity) % l.capacity
		out = append(out, l.ring[idx])
	}
	return out
}

func (l *RingLogger) AllChronological() []LogEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]LogEntry, 0, l.count)
	start := 0
	if l.count == l.capacity {
		start = l.head
	}
	for i := range l.count {
		idx := (start + i) % l.capacity
		out = append(out, l.ring[idx])
	}
	return out
}

func (l *RingLogger) flushLoop() {
	defer close(l.doneCh)
	ticker := time.NewTicker(l.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			l.flushOnce()
		case <-l.stopCh:
			l.flushOnce()
			return
		}
	}
}

func (l *RingLogger) flushOnce() {
	l.mu.Lock()
	if len(l.pending) == 0 {
		l.mu.Unlock()
		return
	}
	batch := make([]LogEntry, len(l.pending))
	copy(batch, l.pending)
	l.pending = l.pending[:0]
	l.mu.Unlock()

	var buf bytes.Buffer
	for _, e := range batch {
		if b, err := json.Marshal(e); err == nil {
			buf.Write(b)
			buf.WriteByte('\n')
		}
	}

	f, err := os.OpenFile(l.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(buf.Bytes())
	_ = f.Close()

	if st, err := os.Stat(l.logFile); err == nil && st.Size() > l.maxFileBytes {
		// Compact log file using in-memory ring snapshot atomically
		snapshot := l.AllChronological()
		var compact bytes.Buffer
		for _, e := range snapshot {
			if b, err := json.Marshal(e); err == nil {
				compact.Write(b)
				compact.WriteByte('\n')
			}
		}
		tmp := l.logFile + ".tmp"
		if os.WriteFile(tmp, compact.Bytes(), 0o600) == nil {
			_ = os.Rename(tmp, l.logFile)
		}
	}
}

func (l *RingLogger) Close() {
	select {
	case <-l.stopCh:
		return
	default:
		close(l.stopCh)
		<-l.doneCh
	}
}
