package logbuf

import (
	"bytes"
	"sync"
)

// RingBuffer stores the most recent log lines in memory for live dashboard viewing.
type RingBuffer struct {
	mu      sync.Mutex
	max     int
	lines   []string
	partial bytes.Buffer
}

var defaultBuf = New(500)

// Default returns the process-wide shared log ring buffer.
func Default() *RingBuffer {
	return defaultBuf
}

// New creates a RingBuffer retaining up to maxLines lines.
func New(maxLines int) *RingBuffer {
	if maxLines <= 0 {
		maxLines = 500
	}
	return &RingBuffer{max: maxLines}
}

// Write implements io.Writer, splitting incoming bytes into lines.
func (r *RingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.partial.Write(p)
	for {
		b := r.partial.Bytes()
		idx := bytes.IndexByte(b, '\n')
		if idx < 0 {
			break
		}
		line := string(bytes.TrimRight(b[:idx], "\r"))
		r.partial.Next(idx + 1)
		if line != "" {
			r.lines = append(r.lines, line)
			if len(r.lines) > r.max {
				r.lines = r.lines[len(r.lines)-r.max:]
			}
		}
	}
	return len(p), nil
}

// Lines returns up to limit most recent log lines (oldest to newest).
func (r *RingBuffer) Lines(limit int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(r.lines)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]string, limit)
	copy(out, r.lines[n-limit:])
	return out
}
