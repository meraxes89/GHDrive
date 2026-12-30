package gui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/progress"
)

func TestEventBus_DropOldestNonBlocking(t *testing.T) {
	bus := NewEventBus(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := bus.Subscribe(ctx)
	bus.Publish(EventJobUpdated, "first")
	bus.Publish(EventStatsTick, "second")
	bus.Publish(EventVaultMutated, "third")

	ev1 := <-ch
	ev2 := <-ch
	if ev1.Kind != EventStatsTick || ev2.Kind != EventVaultMutated {
		t.Fatalf("expected drop-oldest to keep [stats.tick, vault.mutated], got [%s, %s]", ev1.Kind, ev2.Kind)
	}
	if ev1.Seq != 2 || ev2.Seq != 3 {
		t.Fatalf("expected monotonic seq [2, 3], got [%d, %d]", ev1.Seq, ev2.Seq)
	}

	cancel()
	select {
	case _, open := <-ch:
		if open {
			t.Fatalf("expected channel to close after context cancel")
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for EventBus subscription close")
	}
}

func TestEventBus_CloseConcurrentSafety(t *testing.T) {
	bus := NewEventBus(8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sub := bus.Subscribe(ctx)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				bus.Publish(EventJobUpdated, j)
			}
		}()
	}
	time.Sleep(time.Millisecond)
	bus.Close()
	bus.Close() // idempotent
	wg.Wait()

	// Drain until closed.
	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-sub:
			if !ok {
				goto closed
			}
		case <-deadline:
			t.Fatal("timed out waiting for subscriber channel to close on EventBus.Close()")
		}
	}
closed:
	after := bus.Subscribe(context.Background())
	if _, ok := <-after; ok {
		t.Fatal("expected Subscribe after Close to return a closed channel")
	}
}

func TestEventBus_JobManagerPublishesLifecycle(t *testing.T) {
	bus := NewEventBus(8)
	defer bus.Close()
	jm := NewJobManager(2, 10, 10)
	jm.SetEventBus(bus)

	ch := bus.Subscribe(context.Background())
	id, err := jm.Start(context.Background(), func(context.Context, int64, string, func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatalf("JobManager.Start: %v", err)
	}
	jm.CancelAllAndWait()

	var sawStart, sawDone bool
	for i := 0; i < 2; i++ {
		select {
		case ev := <-ch:
			if ev.Kind != EventJobUpdated {
				t.Fatalf("unexpected kind %s", ev.Kind)
			}
			m := ev.Payload.(map[string]any)
			if m["id"] != id {
				t.Fatalf("unexpected job id %v want %d", m["id"], id)
			}
			if fin, _ := m["finished"].(bool); fin {
				sawDone = true
			} else {
				sawStart = true
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for job lifecycle event %d", i)
		}
	}
	if !sawStart || !sawDone {
		t.Fatalf("missing lifecycle events: sawStart=%v sawDone=%v", sawStart, sawDone)
	}
}

func TestServer_APIOriginGuardAndSSEShutdown(t *testing.T) {
	srv, pw, _ := newTestGUIServer(t, func(c *Config) { c.ReadWrite = true })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addr, err := srv.Start(ctx)
	if err != nil {
		t.Fatalf("srv.Start: %v", err)
	}

	// Cross-site Sec-Fetch-Site must be blocked on /api/*.
	req := httptest.NewRequest(http.MethodGet, "http://"+addr+"/api/events", nil)
	req.Host = addr
	req.SetBasicAuth("ghdrive", pw)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site /api/events code = %d, want 403", rec.Code)
	}

	// Mismatched Origin must be blocked on /api/*.
	req = httptest.NewRequest(http.MethodGet, "http://"+addr+"/api/events", nil)
	req.Host = addr
	req.SetBasicAuth("ghdrive", pw)
	req.Header.Set("Origin", "http://evil.example")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad-origin /api/events code = %d, want 403", rec.Code)
	}

	// Open real SSE stream and assert Shutdown returns promptly (< 2s).
	sseReq, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/api/events", nil)
	sseReq.SetBasicAuth("ghdrive", pw)
	resp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/events status = %d, want 200", resp.StatusCode)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	start := time.Now()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("srv.Shutdown hung or failed with active SSE client: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("srv.Shutdown took too long (%v) with active SSE client", elapsed)
	}
}
