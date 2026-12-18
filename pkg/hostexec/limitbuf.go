package hostexec

import (
	"bytes"
	"sync"
)

// LimitedBuffer is a goroutine-safe writer that keeps at most max bytes and
// records whether anything was dropped. Moved unchanged from D56's
// cmd/workbench-server limitedBuffer (D57 §5.2.1).
type LimitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

// NewLimitedBuffer returns a buffer capped at max bytes (<=0 means unbounded).
func NewLimitedBuffer(max int) *LimitedBuffer { return &LimitedBuffer{max: max} }

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	origLen := len(p)
	if b.max > 0 {
		rem := b.max - b.buf.Len()
		if rem <= 0 {
			b.truncated = true
			return origLen, nil
		}
		if len(p) > rem {
			p = p[:rem]
			b.truncated = true
		}
	}
	_, _ = b.buf.Write(p)
	return origLen, nil
}

func (b *LimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *LimitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}
