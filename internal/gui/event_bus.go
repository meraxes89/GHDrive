package gui

import (
	"context"
	"sync"
	"time"
)

// EventKind classifies domain events published over the in-process EventBus
// and (in future slices) streamed over GET /api/events SSE.
type EventKind string

const (
	EventJobUpdated   EventKind = "job.updated"
	EventStatsTick    EventKind = "stats.tick"
	EventVaultMutated EventKind = "vault.mutated"
)

// DomainEvent is an immutable event envelope broadcast to EventBus subscribers.
type DomainEvent struct {
	Seq     uint64    `json:"seq"`
	Kind    EventKind `json:"kind"`
	Time    time.Time `json:"time"`
	Payload any       `json:"payload"`
}

const defaultEventBufSize = 64

// EventBus is a bounded, non-blocking pub/sub hub. Slow subscribers drop their
// oldest buffered event rather than stalling producers.
type EventBus struct {
	mu      sync.Mutex
	nextSeq uint64
	nextSub uint64
	bufSize int
	subs    map[uint64]chan DomainEvent
}

// NewEventBus creates an EventBus with the given per-subscriber buffer capacity.
func NewEventBus(bufSize int) *EventBus {
	if bufSize <= 0 {
		bufSize = defaultEventBufSize
	}
	return &EventBus{
		bufSize: bufSize,
		subs:    make(map[uint64]chan DomainEvent),
	}
}

// Publish broadcasts an event to all current subscribers without blocking.
func (b *EventBus) Publish(kind EventKind, payload any) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.nextSeq++
	ev := DomainEvent{
		Seq:     b.nextSeq,
		Kind:    kind,
		Time:    time.Now().UTC(),
		Payload: payload,
	}
	for _, ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest event so slow clients never block producers.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
	b.mu.Unlock()
}

// Subscribe returns a receive-only channel that closes when ctx is done.
func (b *EventBus) Subscribe(ctx context.Context) <-chan DomainEvent {
	ch := make(chan DomainEvent, b.bufSize)
	if b == nil {
		close(ch)
		return ch
	}
	b.mu.Lock()
	b.nextSub++
	id := b.nextSub
	b.subs[id] = ch
	b.mu.Unlock()

	go func() {
		<-ctx.Done()
		b.mu.Lock()
		if sub, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(sub)
		}
		b.mu.Unlock()
	}()
	return ch
}
