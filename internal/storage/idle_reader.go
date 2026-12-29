package storage

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// idleTimeoutReader wraps a streaming io.ReadCloser with a sliding idle/stall
// timeout (via context cancellation) and an optional atomic byte counter.
// Using time.AfterFunc keeps overhead minimal and avoids leaking goroutines.
type idleTimeoutReader struct {
	rc      io.ReadCloser
	cancel  context.CancelFunc
	timeout time.Duration
	counter *atomic.Int64

	mu     sync.Mutex
	timer  *time.Timer
	closed bool
}

func newIdleTimeoutReader(rc io.ReadCloser, cancel context.CancelFunc, timeout time.Duration, counter *atomic.Int64) io.ReadCloser {
	r := &idleTimeoutReader{
		rc:      rc,
		cancel:  cancel,
		timeout: timeout,
		counter: counter,
	}
	if timeout > 0 && cancel != nil {
		r.timer = time.AfterFunc(timeout, cancel)
	}
	return r
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 {
		if r.counter != nil {
			r.counter.Add(int64(n))
		}
		r.resetTimer()
	}
	return n, err
}

func (r *idleTimeoutReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
	}
	r.mu.Unlock()

	err := r.rc.Close()
	if r.cancel != nil {
		r.cancel()
	}
	return err
}

func (r *idleTimeoutReader) resetTimer() {
	if r.timeout <= 0 || r.cancel == nil {
		return
	}
	r.mu.Lock()
	if !r.closed && r.timer != nil {
		r.timer.Reset(r.timeout)
	}
	r.mu.Unlock()
}
