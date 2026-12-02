package netx

import (
	"bytes"
	"errors"
	"io"
	"sync"
)

const DefaultMaxSSEEventBytes = 8 * 1024 * 1024

var ErrSSEFrameTooLarge = errors.New("上游单个 SSE 事件超过大小限制 (8MB)")

var readBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

// SSEScanner implements a zero-regex, byte-cursor Server-Sent Events parser.
// By scanning raw byte slices for '\n' delimiters before UTF-8 decoding, it handles
// arbitrary 1-byte TCP fragmentation and multi-byte UTF-8 rune splits with minimal allocations.
type SSEScanner struct {
	r        io.Reader
	maxBytes int

	buf      []byte
	dataBuf  bytes.Buffer
	hasData  bool
	readDone bool
}

func NewSSEScanner(r io.Reader, maxEventBytes int) *SSEScanner {
	if maxEventBytes <= 0 {
		maxEventBytes = DefaultMaxSSEEventBytes
	}
	return &SSEScanner{
		r:        r,
		maxBytes: maxEventBytes,
		buf:      make([]byte, 0, 16*1024),
	}
}

// Next returns the concatenated "data:" payload of the next non-empty SSE event frame.
// Comment frames (": ...") and non-data fields are skipped per RFC 8895.
// Returns ("", io.EOF) when the stream ends cleanly.
func (s *SSEScanner) Next() (string, error) {
	chunkPtr := readBufPool.Get().(*[]byte)
	chunk := *chunkPtr
	defer readBufPool.Put(chunkPtr)

	for {
		for {
			nl := bytes.IndexByte(s.buf, '\n')
			if nl < 0 {
				break
			}
			line := s.buf[:nl]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			// Advance cursor and compact when prefix exceeds half capacity
			s.buf = s.buf[nl+1:]
			if len(s.buf) == 0 {
				s.buf = s.buf[:0]
			}

			if len(line) == 0 {
				// Blank line dispatches accumulated event
				if s.hasData {
					out := s.dataBuf.String()
					s.dataBuf.Reset()
					s.hasData = false
					trimmed := trimASCII(out)
					if trimmed != "" {
						return trimmed, nil
					}
				}
				continue
			}

			if line[0] == ':' {
				// SSE comment / keepalive frame
				continue
			}

			if bytes.HasPrefix(line, []byte("data:")) {
				val := line[5:]
				if len(val) > 0 && val[0] == ' ' {
					val = val[1:]
				}
				if s.dataBuf.Len()+len(val)+1 > s.maxBytes {
					return "", ErrSSEFrameTooLarge
				}
				if s.hasData {
					s.dataBuf.WriteByte('\n')
				}
				s.dataBuf.Write(val)
				s.hasData = true
			}
		}

		if s.readDone {
			// Process any trailing line without final newline
			if len(s.buf) > 0 {
				line := s.buf
				if line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				s.buf = s.buf[:0]
				if bytes.HasPrefix(line, []byte("data:")) {
					val := line[5:]
					if len(val) > 0 && val[0] == ' ' {
						val = val[1:]
					}
					if s.hasData {
						s.dataBuf.WriteByte('\n')
					}
					s.dataBuf.Write(val)
					s.hasData = true
				}
			}
			if s.hasData {
				out := s.dataBuf.String()
				s.dataBuf.Reset()
				s.hasData = false
				trimmed := trimASCII(out)
				if trimmed != "" {
					return trimmed, nil
				}
			}
			return "", io.EOF
		}

		if len(s.buf) > s.maxBytes {
			return "", ErrSSEFrameTooLarge
		}

		n, err := s.r.Read(chunk)
		if n > 0 {
			if len(s.buf)+n > s.maxBytes {
				return "", ErrSSEFrameTooLarge
			}
			s.buf = append(s.buf, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.readDone = true
				continue
			}
			return "", err
		}
	}
}

func trimASCII(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t' || s[start] == '\r' || s[start] == '\n') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\r' || s[end-1] == '\n') {
		end--
	}
	return s[start:end]
}
