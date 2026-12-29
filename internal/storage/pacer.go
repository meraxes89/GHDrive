package storage

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultWriteSpacing = 150 * time.Millisecond
	defaultMaxSleep     = 30 * time.Second
	defaultMaxRetryWait = 60 * time.Second
	defaultMaxRetries   = 5
	primaryLowWaterMark = 100
)

type clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type lane int

const (
	laneRead lane = iota
	laneWrite
)

// pacer implements a shared, Rclone-style AIMD rate-limit coordinator with:
//   - process-wide cooldown gate (Retry-After / X-RateLimit-Reset)
//   - single-canary wake-up after cooldown expires (no thundering herd)
//   - monotonic primary quota tracking with smooth cruise pacing below lowWaterMark
//   - minimum write inter-request spacing to avoid GitHub secondary abuse limits
type pacer struct {
	clock        clock
	writeSpacing time.Duration
	maxSleep     time.Duration
	maxRetryWait time.Duration

	mu               sync.Mutex
	blockedUntil     time.Time
	canaryInFlight   bool
	curSleep         time.Duration
	nextWriteAt      time.Time
	primaryRemaining int
	primaryReset     time.Time
	hasPrimary       bool
	rateLimitWaits   atomic.Int64

	// Gate 0: proactive transactions-per-second token bucket (--tpslimit).
	tpsLimit  float64
	tpsBurst  int
	tpsTokens float64
	tpsLast   time.Time
}

func (p *pacer) setTPSLimit(limit float64, burst int) {
	if limit <= 0 {
		return
	}
	if burst < 1 {
		burst = 1
	} else if burst > 100 {
		burst = 100
	}
	p.mu.Lock()
	p.tpsLimit = limit
	p.tpsBurst = burst
	p.tpsTokens = float64(burst)
	p.tpsLast = p.clock.Now()
	p.mu.Unlock()
}

func newPacer(clk clock) *pacer {
	if clk == nil {
		clk = realClock{}
	}
	return &pacer{
		clock:        clk,
		writeSpacing: defaultWriteSpacing,
		maxSleep:     defaultMaxSleep,
		maxRetryWait: defaultMaxRetryWait,
	}
}

// Acquire blocks until the caller is allowed to issue one API request on l.
// Returns (isCanary, err). If isCanary is true, the caller MUST report the
// outcome via OnSuccess, OnThrottle, or OnError (or ReleaseCanary) to unblock
// waiting sibling goroutines.
func (p *pacer) Acquire(ctx context.Context, l lane) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		p.mu.Lock()
		now := p.clock.Now()

		// 0. Proactive TPS token bucket (--tpslimit).
		if p.tpsLimit > 0 {
			if p.tpsLast.IsZero() {
				p.tpsLast = now
			} else if dt := now.Sub(p.tpsLast).Seconds(); dt > 0 {
				p.tpsLast = now
				p.tpsTokens += dt * p.tpsLimit
				if p.tpsTokens > float64(p.tpsBurst) {
					p.tpsTokens = float64(p.tpsBurst)
				}
			}
			if p.tpsTokens < 1.0 {
				deficit := 1.0 - p.tpsTokens
				tpsWait := time.Duration((deficit / p.tpsLimit) * float64(time.Second))
				if tpsWait < time.Millisecond {
					tpsWait = time.Millisecond
				}
				p.mu.Unlock()
				if err := p.clock.Sleep(ctx, tpsWait); err != nil {
					return false, err
				}
				continue
			}
			p.tpsTokens -= 1.0
		}

		// 1. Global cooldown gate.
		if now.Before(p.blockedUntil) {
			wait := p.blockedUntil.Sub(now)
			p.mu.Unlock()
			p.rateLimitWaits.Add(1)
			if err := p.clock.Sleep(ctx, wait); err != nil {
				return false, err
			}
			continue
		}

		// 2. Single-canary wake-up when recovering from a cooldown.
		isCanary := false
		if !p.blockedUntil.IsZero() {
			if p.canaryInFlight {
				p.mu.Unlock()
				p.rateLimitWaits.Add(1)
				if err := p.clock.Sleep(ctx, 25*time.Millisecond); err != nil {
					return false, err
				}
				continue
			}
			p.canaryInFlight = true
			isCanary = true
		}

		// 3. Proactive cruise pacing when primary quota drops below lowWaterMark.
		var wait time.Duration
		if p.hasPrimary && p.primaryRemaining < primaryLowWaterMark && now.Before(p.primaryReset) {
			rem := p.primaryRemaining
			if rem < 1 {
				rem = 1
			}
			cruise := p.primaryReset.Sub(now) / time.Duration(rem)
			if cruise > wait {
				wait = cruise
			}
		}

		// 4. AIMD backoff spacing & write lane spacing.
		if p.curSleep > wait {
			wait = p.curSleep
		}
		if l == laneWrite {
			if now.Before(p.nextWriteAt) {
				if d := p.nextWriteAt.Sub(now); d > wait {
					wait = d
				}
			}
			base := now
			if base.Before(p.nextWriteAt) {
				base = p.nextWriteAt
			}
			p.nextWriteAt = base.Add(p.writeSpacing)
		}
		p.mu.Unlock()

		if wait > 0 {
			if err := p.clock.Sleep(ctx, wait); err != nil {
				if isCanary {
					p.ReleaseCanary()
				}
				return false, err
			}
		}
		return isCanary, nil
	}
}

// ReleaseCanary clears canaryInFlight without altering cooldown state.
func (p *pacer) ReleaseCanary() {
	p.mu.Lock()
	p.canaryInFlight = false
	p.mu.Unlock()
}

// OnSuccess decays AIMD sleep by 25% and opens the cooldown gate if canary.
func (p *pacer) OnSuccess(isCanary bool) {
	p.mu.Lock()
	if isCanary {
		p.canaryInFlight = false
		p.blockedUntil = time.Time{}
	}
	if p.curSleep > 0 {
		p.curSleep = (p.curSleep * 3) / 4
		if p.curSleep < 10*time.Millisecond {
			p.curSleep = 0
		}
	}
	p.mu.Unlock()
}

// OnError doubles AIMD sleep up to maxSleep and returns the suggested wait.
func (p *pacer) OnError(isCanary bool) time.Duration {
	p.mu.Lock()
	if isCanary {
		p.canaryInFlight = false
	}
	if p.curSleep == 0 {
		p.curSleep = 500 * time.Millisecond
	} else {
		p.curSleep *= 2
		if p.curSleep > p.maxSleep {
			p.curSleep = p.maxSleep
		}
	}
	wait := jitter(p.curSleep)
	p.mu.Unlock()
	return wait
}

// OnThrottle sets the global cooldown floor and returns the wait duration.
func (p *pacer) OnThrottle(isCanary bool, retryAfter time.Duration) time.Duration {
	p.mu.Lock()
	now := p.clock.Now()
	if isCanary {
		p.canaryInFlight = false
	}
	if retryAfter <= 0 {
		if p.curSleep == 0 {
			p.curSleep = 1 * time.Second
		} else {
			p.curSleep *= 2
			if p.curSleep > p.maxSleep {
				p.curSleep = p.maxSleep
			}
		}
		retryAfter = jitter(p.curSleep)
	}
	if retryAfter > p.maxRetryWait {
		retryAfter = p.maxRetryWait
	}
	until := now.Add(retryAfter)
	if until.After(p.blockedUntil) {
		p.blockedUntil = until
	}
	p.mu.Unlock()
	return retryAfter
}

// ObserveHeaders updates monotonic primary rate-limit quota tracking.
func (p *pacer) ObserveHeaders(h http.Header) {
	if h == nil {
		return
	}
	remStr := h.Get("X-RateLimit-Remaining")
	resetStr := h.Get("X-RateLimit-Reset")
	if remStr == "" || resetStr == "" {
		return
	}
	rem, err := strconv.Atoi(strings.TrimSpace(remStr))
	if err != nil {
		return
	}
	resetUnix, err := strconv.ParseInt(strings.TrimSpace(resetStr), 10, 64)
	if err != nil {
		return
	}
	reset := time.Unix(resetUnix, 0)

	p.mu.Lock()
	if !p.hasPrimary || reset.After(p.primaryReset) || (reset.Equal(p.primaryReset) && rem < p.primaryRemaining) {
		p.hasPrimary = true
		p.primaryReset = reset
		p.primaryRemaining = rem
	}
	p.mu.Unlock()
}

// parseRetryAfter parses Retry-After (integer seconds or HTTP-date) or falls
// back to X-RateLimit-Reset when X-RateLimit-Remaining == "0".
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		if ts, err := http.ParseTime(ra); err == nil {
			if d := ts.Sub(now); d > 0 {
				return d
			}
		}
	}
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
		if resetStr := strings.TrimSpace(h.Get("X-RateLimit-Reset")); resetStr != "" {
			if resetUnix, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
				if d := time.Unix(resetUnix, 0).Sub(now); d > 0 {
					return d
				}
			}
		}
	}
	return 0
}

// isRateLimitResponse distinguishes retryable rate limits (429 and secondary
// 403s) from fatal ErrUnauthorized 401/403 responses.
func isRateLimitResponse(statusCode int, h http.Header, msg string) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	if statusCode != http.StatusForbidden {
		return false
	}
	if strings.TrimSpace(h.Get("Retry-After")) != "" {
		return true
	}
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
		return true
	}
	low := strings.ToLower(msg)
	return strings.Contains(low, "rate limit") ||
		strings.Contains(low, "abuse detection") ||
		strings.Contains(low, "too many requests")
}

// jitter returns full jitter in [d/2, d].
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}
