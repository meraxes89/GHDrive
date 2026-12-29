package bwlimit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

func simpleParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "MiB"):
		mult = 1024 * 1024
		s = strings.TrimSuffix(s, "MiB")
	case strings.HasSuffix(s, "KiB"):
		mult = 1024
		s = strings.TrimSuffix(s, "KiB")
	case strings.HasSuffix(s, "M"):
		mult = 1024 * 1024
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult = 1024
		s = strings.TrimSuffix(s, "K")
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, err
	}
	return v * mult, nil
}

func TestParseSpec(t *testing.T) {
	up, down, err := ParseSpec("5MiB/s:2MiB/s", simpleParseSize)
	if err != nil || up != 5*1024*1024 || down != 2*1024*1024 {
		t.Fatalf("unexpected parse: up=%d down=%d err=%v", up, down, err)
	}
	up, down, err = ParseSpec("off:100KiB", simpleParseSize)
	if err != nil || up != 0 || down != 100*1024 {
		t.Fatalf("unexpected parse: up=%d down=%d err=%v", up, down, err)
	}
	if _, _, err := ParseSpec("500", simpleParseSize); !errors.Is(err, ErrInvalidRate) {
		t.Fatalf("expected ErrInvalidRate for <1KiB/s, got %v", err)
	}
	if _, _, err := ParseSpec("1M:2M:3M", simpleParseSize); !errors.Is(err, ErrInvalidRate) {
		t.Fatalf("expected ErrInvalidRate for >2 parts, got %v", err)
	}
}

func TestLimiter_ShortReadExactAndReadSeeker(t *testing.T) {
	lim, err := NewLimiter(1024*1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("x"), 5000)
	var observed int64
	rs := lim.WrapReadSeeker(context.Background(), bytes.NewReader(data), func(n int64) error {
		observed += n
		return nil
	})
	got, err := io.ReadAll(rs)
	if err != nil || len(got) != len(data) || observed != int64(len(data)) {
		t.Fatalf("read mismatch: len=%d observed=%d err=%v", len(got), observed, err)
	}
	pos, err := rs.Seek(0, io.SeekStart)
	if err != nil || pos != 0 {
		t.Fatalf("seek failed: pos=%d err=%v", pos, err)
	}
	got2, err := io.ReadAll(rs)
	if err != nil || len(got2) != len(data) {
		t.Fatalf("second read mismatch: len=%d err=%v", len(got2), err)
	}
}

func TestLimiter_ToggleWakesWaiterImmediately(t *testing.T) {
	lim, err := NewLimiter(1024, nil) // very slow: 1 KiB/s
	if err != nil {
		t.Fatal(err)
	}
	// Drain initial burst so next WaitN blocks.
	if err := lim.WaitN(context.Background(), int(MinBurst)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- lim.WaitN(context.Background(), 4096)
	}()
	time.Sleep(25 * time.Millisecond)
	if off := lim.Toggle(); !off {
		t.Fatal("expected Toggle() to turn limiter off")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("waiter did not wake promptly after Toggle() off (elapsed=%v)", time.Since(start))
	}
}

func TestLimiter_CancelReturnsPromptly(t *testing.T) {
	lim, err := NewLimiter(1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = lim.WaitN(context.Background(), int(MinBurst))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := lim.WaitN(ctx, 4096); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}
