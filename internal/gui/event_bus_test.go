package gui

import (
	"context"
	"testing"
	"time"
)

func TestEventBus_DropOldestNonBlocking(t *testing.T) {
	bus := NewEventBus(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := bus.Subscribe(ctx)
	bus.Publish(EventJobUpdated, "first")
	bus.Publish(EventStatsTick, "second")
	bus.Publish(EventVaultMutated, "third")

	got1 := <-ch
	got2 := <-ch
	if got1.Seq != 2 || got2.Seq != 3 {
		t.Fatalf("expected newest events [2,3] after drop-oldest, got [%d,%d]", got1.Seq, got2.Seq)
	}
	if got1.Kind != EventStatsTick || got2.Kind != EventVaultMutated {
		t.Fatalf("unexpected event kinds: %q, %q", got1.Kind, got2.Kind)
	}

	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatalf("expected channel to close after cancel")
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for EventBus subscription close")
	}
}
