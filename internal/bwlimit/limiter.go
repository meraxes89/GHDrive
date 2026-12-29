package bwlimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	MinRateBPS int64 = 1024        // 1 KiB/s floor prevents TCP stall / idle timeouts
	MinBurst   int64 = 16 * 1024   // 16 KiB
	MaxBurst   int64 = 1024 * 1024 // 1 MiB
	minChunk         = 1024        // 1 KiB
	maxChunk         = 32 * 1024   // 32 KiB
)

// ErrInvalidRate is returned when a bandwidth rate is negative or between 1 B/s and 1023 B/s.
var ErrInvalidRate = errors.New("bwlimit: invalid rate")

// Timer is the minimal timer interface used by Clock for deterministic tests.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// Clock abstracts time for deterministic unit tests.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }
func (r realTimer) Stop() bool          { return r.t.Stop() }

type realClock struct{}

func (realClock) Now() time.Time                 { return time.Now() }
func (realClock) NewTimer(d time.Duration) Timer { return realTimer{t: time.NewTimer(d)} }

// Limiter is a goroutine-safe, context-aware token bucket supporting live
// SetRate and Toggle with immediate broadcast wake-up for sleeping waiters.
type Limiter struct {
	clock Clock

	mu      sync.Mutex
	rateBPS int64
	burst   int64
	tokens  float64
	last    time.Time
	off     bool
	wakeCh  chan struct{}
}

// DualLimiter holds independent upload (Tx) and download (Rx) limiters.
type DualLimiter struct {
	Tx *Limiter
	Rx *Limiter
}

// NewDualLimiter builds a DualLimiter where 0 means unlimited on that direction.
func NewDualLimiter(upBPS, downBPS int64, clk Clock) (*DualLimiter, error) {
	tx, err := NewLimiter(upBPS, clk)
	if err != nil {
		return nil, fmt.Errorf("upload limit: %w", err)
	}
	rx, err := NewLimiter(downBPS, clk)
	if err != nil {
		return nil, fmt.Errorf("download limit: %w", err)
	}
	return &DualLimiter{Tx: tx, Rx: rx}, nil
}

// Toggle flips both directions off/on and returns whether limiting is now off.
func (d *DualLimiter) Toggle() bool {
	if d == nil {
		return true
	}
	offTx, offRx := true, true
	if d.Tx != nil {
		offTx = d.Tx.Toggle()
	}
	if d.Rx != nil {
		offRx = d.Rx.Toggle()
	}
	return offTx && offRx
}

// NewLimiter creates a token bucket rate limiter. rateBPS == 0 disables limiting.
func NewLimiter(rateBPS int64, clk Clock) (*Limiter, error) {
	if rateBPS < 0 || (rateBPS > 0 && rateBPS < MinRateBPS) {
		return nil, fmt.Errorf("%w: %d B/s (must be 0 or >= %d)", ErrInvalidRate, rateBPS, MinRateBPS)
	}
	if clk == nil {
		clk = realClock{}
	}
	burst := computeBurst(rateBPS)
	return &Limiter{
		clock:   clk,
		rateBPS: rateBPS,
		burst:   burst,
		tokens:  float64(burst),
		last:    clk.Now(),
		off:     rateBPS == 0,
		wakeCh:  make(chan struct{}),
	}, nil
}

func computeBurst(rateBPS int64) int64 {
	if rateBPS <= 0 {
		return MaxBurst
	}
	b := rateBPS / 4
	if b < MinBurst {
		return MinBurst
	}
	if b > MaxBurst {
		return MaxBurst
	}
	return b
}

func (l *Limiter) wakeLocked() {
	close(l.wakeCh)
	l.wakeCh = make(chan struct{})
}

func (l *Limiter) refillLocked(now time.Time) {
	if l.last.IsZero() {
		l.last = now
		return
	}
	dt := now.Sub(l.last).Seconds()
	if dt <= 0 {
		return
	}
	l.last = now
	if l.rateBPS <= 0 {
		return
	}
	l.tokens += dt * float64(l.rateBPS)
	if l.tokens > float64(l.burst) {
		l.tokens = float64(l.burst)
	}
}

// SetRate updates the limit dynamically. Increasing the rate or disabling (0)
// wakes sleeping waiters immediately.
func (l *Limiter) SetRate(rateBPS int64) error {
	if l == nil {
		return nil
	}
	if rateBPS < 0 || (rateBPS > 0 && rateBPS < MinRateBPS) {
		return fmt.Errorf("%w: %d B/s (must be 0 or >= %d)", ErrInvalidRate, rateBPS, MinRateBPS)
	}
	l.mu.Lock()
	prev := l.rateBPS
	l.rateBPS = rateBPS
	l.burst = computeBurst(rateBPS)
	if l.tokens > float64(l.burst) {
		l.tokens = float64(l.burst)
	}
	l.off = rateBPS == 0
	if rateBPS == 0 || rateBPS > prev {
		l.wakeLocked()
	}
	l.mu.Unlock()
	return nil
}

// Toggle flips the limiter off/on and wakes sleeping waiters immediately when disabled.
func (l *Limiter) Toggle() (off bool) {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rateBPS == 0 {
		l.off = true
		return true
	}
	l.off = !l.off
	if l.off {
		l.wakeLocked()
	}
	return l.off
}

// Status returns the configured rate and whether limiting is currently off.
func (l *Limiter) Status() (rateBPS int64, off bool) {
	if l == nil {
		return 0, true
	}
	l.mu.Lock()
	rateBPS, off = l.rateBPS, l.off || l.rateBPS == 0
	l.mu.Unlock()
	return rateBPS, off
}

// MaxChunk returns the read slice size clamp(rate/8, 1 KiB, 32 KiB).
func (l *Limiter) MaxChunk() int {
	if l == nil {
		return maxChunk
	}
	l.mu.Lock()
	rate, off := l.rateBPS, l.off
	l.mu.Unlock()
	if off || rate <= 0 {
		return maxChunk
	}
	c := int(rate / 8)
	if c < minChunk {
		return minChunk
	}
	if c > maxChunk {
		return maxChunk
	}
	return c
}

// WaitN consumes n tokens, sleeping without holding l.mu when needed.
// Always responds immediately to ctx cancellation, Toggle() off, or SetRate() increases.
func (l *Limiter) WaitN(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := int64(n)
	for remaining > 0 {
		l.mu.Lock()
		if l.off || l.rateBPS <= 0 {
			l.mu.Unlock()
			return nil
		}
		now := l.clock.Now()
		l.refillLocked(now)

		take := remaining
		if take > l.burst {
			take = l.burst
		}
		if l.tokens >= float64(take) {
			l.tokens -= float64(take)
			remaining -= take
			l.mu.Unlock()
			continue
		}
		deficit := float64(take) - l.tokens
		waitSec := deficit / float64(l.rateBPS)
		waitDur := time.Duration(waitSec * float64(time.Second))
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		wake := l.wakeCh
		l.mu.Unlock()

		tm := l.clock.NewTimer(waitDur)
		select {
		case <-tm.C():
			tm.Stop()
		case <-wake:
			tm.Stop()
		case <-ctx.Done():
			tm.Stop()
			return ctx.Err()
		}
	}
	return nil
}
