package storage

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	f.mu.Lock()
	f.sleeps = append(f.sleeps, d)
	f.now = f.now.Add(d)
	f.mu.Unlock()
	return nil
}

func TestPacerGlobalCooldownAndCanaryWakeup(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)
	p := newPacer(clk)

	// Trigger a 2-second global throttle.
	wait := p.OnThrottle(false, 2*time.Second)
	if wait != 2*time.Second {
		t.Fatalf("wait = %v, want 2s", wait)
	}

	// First caller advances past cooldown and becomes the single canary.
	isCanary, err := p.Acquire(context.Background(), laneRead)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if !isCanary {
		t.Fatal("first caller after cooldown must be canary")
	}

	// Simulate canary success -> clears cooldown gate for everyone.
	p.OnSuccess(isCanary)

	// Next caller should NOT be marked canary.
	isCanary2, err := p.Acquire(context.Background(), laneRead)
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if isCanary2 {
		t.Fatal("caller after canary success should not be canary")
	}
	p.OnSuccess(false)
}

func TestPacerAIMDBackoffAndDecay(t *testing.T) {
	clk := newFakeClock(time.Now())
	p := newPacer(clk)

	w1 := p.OnError(false)
	if w1 <= 0 || p.curSleep != 500*time.Millisecond {
		t.Fatalf("first error curSleep=%v wait=%v", p.curSleep, w1)
	}
	_ = p.OnError(false)
	if p.curSleep != 1*time.Second {
		t.Fatalf("second error should double curSleep to 1s, got %v", p.curSleep)
	}
	p.OnSuccess(false)
	if p.curSleep != 750*time.Millisecond {
		t.Fatalf("success should decay curSleep by 25%% to 750ms, got %v", p.curSleep)
	}
}

func TestParseRetryAfterAnd403Classifier(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	h1 := http.Header{}
	h1.Set("Retry-After", "42")
	if got := parseRetryAfter(h1, now); got != 42*time.Second {
		t.Fatalf("delta Retry-After = %v, want 42s", got)
	}

	h2 := http.Header{}
	h2.Set("Retry-After", now.Add(15*time.Second).Format(http.TimeFormat))
	if got := parseRetryAfter(h2, now); got != 15*time.Second {
		t.Fatalf("HTTP-date Retry-After = %v, want 15s", got)
	}

	h3 := http.Header{}
	h3.Set("X-RateLimit-Remaining", "0")
	h3.Set("X-RateLimit-Reset", "1767268830") // now + 30s
	if got := parseRetryAfter(h3, now); got != 30*time.Second {
		t.Fatalf("X-RateLimit-Reset fallback = %v, want 30s", got)
	}

	// 403 classification.
	if !isRateLimitResponse(http.StatusTooManyRequests, http.Header{}, "") {
		t.Fatal("429 must be rate limit")
	}
	if !isRateLimitResponse(http.StatusForbidden, h1, "") {
		t.Fatal("403 with Retry-After must be rate limit")
	}
	if !isRateLimitResponse(http.StatusForbidden, http.Header{}, "You have exceeded a secondary rate limit.") {
		t.Fatal("403 secondary rate limit message must be rate limit")
	}
	if isRateLimitResponse(http.StatusForbidden, http.Header{}, "Resource not accessible by integration") {
		t.Fatal("403 scope error must NOT be treated as rate limit")
	}
	if isRateLimitResponse(http.StatusUnauthorized, http.Header{}, "Bad credentials") {
		t.Fatal("401 must NOT be treated as rate limit")
	}
}
