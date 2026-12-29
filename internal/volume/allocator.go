package volume

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/meraxes89/GHDrive/internal/storage"
)

// SlotOutcome reports the final result of an upload using a reserved Slot.
type SlotOutcome uint8

const (
	OutcomeCommitted     SlotOutcome = iota // 201 Created: confirmed new asset
	OutcomeAlreadyExists                    // 422 AlreadyExists: count unchanged
	OutcomeFailed                           // Definite pre-send / 4xx failure
	OutcomeAmbiguous                        // Timeout / dropped stream: stays uncertain
)

// Slot is an immutable reservation bound to a specific VolumeTag.
type Slot struct {
	VolumeTag string
	release   func(SlotOutcome)
}

// Release frees or commits the slot idempotently against its own VolumeTag.
func (s *Slot) Release(outcome SlotOutcome) {
	if s != nil && s.release != nil {
		s.release(outcome)
	}
}

// AllocatorConfig configures the thread-safe per-device data volume allocator.
type AllocatorConfig struct {
	DeviceID string
	SoftCap  int // Defaults to 950; clamped to [1, backendMax-1]
	Logger   *slog.Logger
}

type volState struct {
	committed int
	inFlight  int
	uncertain int
}

// Allocator hands out slots on vol-<devID>-NNNNN without holding mutex across
// network I/O. It rolls over automatically on SoftCap or MarkVolumeFull.
type Allocator struct {
	store   storage.BlobStore
	devID   string
	softCap int
	logger  *slog.Logger

	mu          sync.Mutex
	activeTag   string
	activeSeq   int
	volumes     map[string]*volState
	rolling     bool
	rollDone    chan struct{}
	needRefresh string // tag awaiting store.List reconciliation
}

// NewAllocator constructs an Allocator. Call Init(ctx) before Reserve(ctx).
func NewAllocator(store storage.BlobStore, cfg AllocatorConfig) (*Allocator, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: nil BlobStore", ErrInvalidConfig)
	}
	if cfg.DeviceID == "" {
		return nil, fmt.Errorf("%w: empty DeviceID", ErrInvalidConfig)
	}
	backendMax := store.Capabilities().MaxAssetsPerVolume
	if backendMax <= 1 {
		backendMax = storage.DefaultMaxAssetsPerVol
	}
	softCap := cfg.SoftCap
	if softCap <= 0 {
		softCap = 950
	}
	if softCap >= backendMax {
		softCap = backendMax - 1
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Allocator{
		store:   store,
		devID:   cfg.DeviceID,
		softCap: softCap,
		logger:  logger.With("component", "volume"),
		volumes: make(map[string]*volState),
	}, nil
}

// Init discovers existing vol-<devID>-NNNNN volumes and seeds active state.
func (a *Allocator) Init(ctx context.Context) error {
	prefix := DataVolumePrefix + a.devID + "-"
	vols, err := a.store.ListVolumes(ctx, prefix)
	if err != nil {
		return err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	maxSeq := 0
	var maxTag string
	var maxCount int
	for _, v := range vols {
		_, dev, seq, ok := ParseVolumeTag(v.Tag)
		if !ok || dev != a.devID {
			continue
		}
		a.volumes[v.Tag] = &volState{committed: v.AssetCount}
		if seq > maxSeq {
			maxSeq = seq
			maxTag = v.Tag
			maxCount = v.AssetCount
		}
	}
	a.activeSeq = maxSeq
	if maxSeq > 0 && maxCount < a.softCap {
		a.activeTag = maxTag
	} else {
		a.activeTag = ""
	}
	return nil
}

// ActiveVolume returns the currently active volume tag ("" if none allocated yet).
func (a *Allocator) ActiveVolume() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeTag
}

// Snapshot returns (committed, inFlight, uncertain) for tag.
func (a *Allocator) Snapshot(tag string) (committed, inFlight, uncertain int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	vs := a.volumes[tag]
	if vs == nil {
		return 0, 0, 0
	}
	return vs.committed, vs.inFlight, vs.uncertain
}

// MarkVolumeFull marks tag as full and forces reconciliation/rollover on next Reserve.
func (a *Allocator) MarkVolumeFull(tag string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if vs := a.volumes[tag]; vs != nil {
		vs.committed = a.softCap
	}
	if tag == a.activeTag {
		a.needRefresh = tag
	}
}

// Reserve reserves one upload slot on the active vol-<devID>-NNNNN volume,
// refreshing or rolling over outside the mutex when needed.
func (a *Allocator) Reserve(ctx context.Context) (*Slot, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		a.mu.Lock()
		if a.activeTag != "" && a.needRefresh == "" {
			vs := a.volumes[a.activeTag]
			if vs != nil && vs.committed+vs.inFlight+vs.uncertain < a.softCap {
				vs.inFlight++
				tag := a.activeTag
				a.mu.Unlock()
				return &Slot{
					VolumeTag: tag,
					release:   a.makeOnceRelease(tag),
				}, nil
			}
		}

		if a.rolling {
			ch := a.rollDone
			a.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		a.rolling = true
		ch := make(chan struct{})
		a.rollDone = ch
		refreshTag := a.needRefresh
		nextSeq := a.activeSeq + 1
		a.mu.Unlock()

		// Perform all network I/O strictly outside mutex.
		var refreshedCount int
		var refreshedOK bool
		if refreshTag != "" {
			assets, err := a.store.List(ctx, refreshTag)
			if err == nil {
				refreshedCount = len(assets)
				refreshedOK = true
			}
		}

		if refreshedOK && refreshedCount < a.softCap {
			a.mu.Lock()
			vs := a.ensureStateLocked(refreshTag)
			vs.committed = refreshedCount
			vs.uncertain = 0
			a.needRefresh = ""
			a.rolling = false
			close(ch)
			a.mu.Unlock()
			continue
		}

		nextTag, err := FormatVolumeTag(a.devID, nextSeq)
		if err != nil {
			a.mu.Lock()
			a.needRefresh = ""
			a.rolling = false
			close(ch)
			a.mu.Unlock()
			return nil, err
		}
		vi, err := a.store.EnsureVolume(ctx, nextTag)
		a.mu.Lock()
		if err != nil {
			a.rolling = false
			close(ch)
			a.mu.Unlock()
			return nil, err
		}
		if refreshedOK {
			vsOld := a.ensureStateLocked(refreshTag)
			vsOld.committed = refreshedCount
			vsOld.uncertain = 0
		}
		a.needRefresh = ""
		vs := a.ensureStateLocked(nextTag)
		vs.committed = vi.AssetCount
		a.activeTag = nextTag
		a.activeSeq = nextSeq
		a.rolling = false
		close(ch)
		a.mu.Unlock()
	}
}

func (a *Allocator) ensureStateLocked(tag string) *volState {
	vs := a.volumes[tag]
	if vs == nil {
		vs = &volState{}
		a.volumes[tag] = vs
	}
	return vs
}

func (a *Allocator) makeOnceRelease(tag string) func(SlotOutcome) {
	var once sync.Once
	return func(outcome SlotOutcome) {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			vs := a.ensureStateLocked(tag)
			if vs.inFlight > 0 {
				vs.inFlight--
			}
			switch outcome {
			case OutcomeCommitted:
				vs.committed++
			case OutcomeAmbiguous:
				vs.uncertain++
			case OutcomeAlreadyExists, OutcomeFailed:
				// Count unchanged.
			}
		})
	}
}
