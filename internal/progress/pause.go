package progress

import (
	"context"
	"sync"
)

// PauseGate cooperatively pauses new work dispatch without dropping in-flight transfers.
// All methods are nil-safe (a nil *PauseGate never pauses).
type PauseGate struct {
	mu     sync.Mutex
	paused bool
	resume chan struct{}
}

// NewPauseGate returns an unpaused PauseGate.
func NewPauseGate() *PauseGate {
	return &PauseGate{}
}

// Pause blocks future Wait calls until Resume/Toggle or context cancellation.
func (g *PauseGate) Pause() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused {
		return
	}
	g.paused = true
	g.resume = make(chan struct{})
}

// Resume unblocks all goroutines waiting in Wait.
func (g *PauseGate) Resume() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.paused {
		return
	}
	g.paused = false
	close(g.resume)
	g.resume = nil
}

// Toggle flips pause state and returns the new paused value.
func (g *PauseGate) Toggle() (nowPaused bool) {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused {
		g.paused = false
		close(g.resume)
		g.resume = nil
		return false
	}
	g.paused = true
	g.resume = make(chan struct{})
	return true
}

// IsPaused reports whether the gate is currently paused.
func (g *PauseGate) IsPaused() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused
}

// Wait blocks while paused or until ctx is done. Nil-safe.
func (g *PauseGate) Wait(ctx context.Context) error {
	if g == nil {
		return ctx.Err()
	}
	for {
		g.mu.Lock()
		if !g.paused {
			g.mu.Unlock()
			return ctx.Err()
		}
		ch := g.resume
		g.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
