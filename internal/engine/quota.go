package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ErrMaxTransferReached indicates a transfer stopped cleanly at --max-transfer.
var ErrMaxTransferReached = errors.New("max transfer limit reached")

// CutoffMode controls how TransferBudget enforces --max-transfer.
type CutoffMode uint8

const (
	CutoffSoft     CutoffMode = iota // Default: stop new dispatches; finish in-flight & commit
	CutoffHard                       // Cancel budgetCtx immediately; commit already-completed blobs
	CutoffCautious                   // Atomic reservation before dispatch; clamp active pack target
)

// ParseCutoffMode parses "soft", "hard", or "cautious".
func ParseCutoffMode(s string) (CutoffMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "soft":
		return CutoffSoft, nil
	case "hard":
		return CutoffHard, nil
	case "cautious":
		return CutoffCautious, nil
	default:
		return CutoffSoft, fmt.Errorf("%w: invalid --cutoff-mode %q (expected soft, hard, or cautious)", ErrInvalidConfig, s)
	}
}

func (m CutoffMode) String() string {
	switch m {
	case CutoffHard:
		return "hard"
	case CutoffCautious:
		return "cautious"
	default:
		return "soft"
	}
}

// Reservation holds an atomic byte reservation for CutoffCautious.
type Reservation struct {
	budget   *TransferBudget
	amount   int64
	released bool
	mu       sync.Mutex
}

// Release returns unused reserved bytes back to TransferBudget. Idempotent.
func (r *Reservation) Release() {
	if r == nil || r.budget == nil {
		return
	}
	r.mu.Lock()
	if r.released {
		r.mu.Unlock()
		return
	}
	r.released = true
	amt := r.amount
	r.mu.Unlock()

	r.budget.mu.Lock()
	r.budget.reserved -= amt
	if r.budget.reserved < 0 {
		r.budget.reserved = 0
	}
	r.budget.mu.Unlock()
}

// TransferBudget enforces a shared, race-free wire-byte quota across workers.
// All methods are nil-safe (nil budget = unlimited).
type TransferBudget struct {
	mu              sync.Mutex
	limit           int64
	committed       int64
	reserved        int64
	mode            CutoffMode
	tripped         bool
	skippedOversize int
	cancel          context.CancelFunc
}

// NewTransferBudget returns nil when limit <= 0.
func NewTransferBudget(limit int64, mode CutoffMode, cancel context.CancelFunc) *TransferBudget {
	if limit <= 0 {
		return nil
	}
	return &TransferBudget{
		limit:  limit,
		mode:   mode,
		cancel: cancel,
	}
}

// Mode returns the configured CutoffMode.
func (b *TransferBudget) Mode() CutoffMode {
	if b == nil {
		return CutoffSoft
	}
	return b.mode
}

// Remaining returns bytes left before limit (or math.MaxInt64 if unlimited).
func (b *TransferBudget) Remaining() int64 {
	if b == nil {
		return 1<<62 - 1
	}
	b.mu.Lock()
	rem := b.limit - b.committed - b.reserved
	b.mu.Unlock()
	if rem < 0 {
		return 0
	}
	return rem
}

// TryReserve atomically reserves estWireBytes under CutoffCautious.
// Under soft/hard mode, returns a nil Reservation and !tripped.
func (b *TransferBudget) TryReserve(estWireBytes int64) (*Reservation, bool) {
	if b == nil {
		return nil, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tripped {
		return nil, false
	}
	if b.mode != CutoffCautious {
		return nil, b.committed < b.limit
	}
	if estWireBytes < 0 {
		estWireBytes = 0
	}
	if b.committed+b.reserved+estWireBytes > b.limit {
		return nil, false
	}
	b.reserved += estWireBytes
	return &Reservation{budget: b, amount: estWireBytes}, true
}

// AddWire records exact wire bytes observed on the data plane.
// Under CutoffHard, returns ErrMaxTransferReached and cancels budgetCtx once limit is reached.
func (b *TransferBudget) AddWire(n int64) error {
	if b == nil || n <= 0 {
		return nil
	}
	var cancelFn context.CancelFunc
	var hardErr error

	b.mu.Lock()
	b.committed += n
	if b.committed >= b.limit && !b.tripped {
		b.tripped = true
		if b.mode == CutoffHard {
			cancelFn = b.cancel
			hardErr = ErrMaxTransferReached
		}
	} else if b.tripped && b.mode == CutoffHard {
		hardErr = ErrMaxTransferReached
	}
	b.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	return hardErr
}

// MarkSkippedOversize records a file skipped because it exceeded remaining cautious budget.
func (b *TransferBudget) MarkSkippedOversize() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.tripped = true
	b.skippedOversize++
	b.mu.Unlock()
}

// Tripped reports whether the quota has been reached or an oversize file was skipped.
func (b *TransferBudget) Tripped() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	t := b.tripped
	b.mu.Unlock()
	return t
}

// SkippedOversize returns the count of files skipped as larger than remaining budget.
func (b *TransferBudget) SkippedOversize() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	n := b.skippedOversize
	b.mu.Unlock()
	return n
}

// Snapshot returns (used, limit, tripped).
func (b *TransferBudget) Snapshot() (used, limit int64, tripped bool) {
	if b == nil {
		return 0, 0, false
	}
	b.mu.Lock()
	used, limit, tripped = b.committed, b.limit, b.tripped
	b.mu.Unlock()
	return used, limit, tripped
}
