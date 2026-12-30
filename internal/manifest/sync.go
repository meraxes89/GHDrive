package manifest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// Manager orchestrates lock-serialized Sync, CommitBatch, and Compact across
// S3 BlobStore, S2 Keyring, and the local SQLite Index by delegating each
// stage to focused collaborators (outboxFlusher, snapshotBootstrapper,
// eventReplayer, compactor).
type Manager struct {
	Store          storage.BlobStore
	Keyring        *crypto.Keyring
	Index          *Index
	StateDir       string
	DeviceID       string
	VolumeMaxAsset int // Soft cap per meta-* release (defaults to 950)
	MaxClockDrift  time.Duration
	Now            func() time.Time
	Logger         *slog.Logger
}

func (m *Manager) log() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.New(slog.DiscardHandler)
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) maxAssets() int {
	if m.VolumeMaxAsset > 0 {
		return m.VolumeMaxAsset
	}
	return 950
}

func (m *Manager) maxDrift() time.Duration {
	if m.MaxClockDrift > 0 {
		return m.MaxClockDrift
	}
	return DefaultMaxDrift
}

// SyncPhase identifies the current stage of a manifest sync operation.
type SyncPhase string

const (
	SyncPhaseListVolumes SyncPhase = "list_volumes"
	SyncPhaseBootstrap   SyncPhase = "bootstrap"
	SyncPhaseScanVolumes SyncPhase = "scan_volumes"
	SyncPhaseReplay      SyncPhase = "replay"
	SyncPhaseOutbox      SyncPhase = "outbox"
)

// SyncProgress reports immutable progress snapshots for a single sync call.
type SyncProgress struct {
	Phase      SyncPhase
	Done       int
	Total      int
	BytesDone  int64
	BytesTotal int64
	Message    string
}

// SyncOptions configures a single SyncPull / Sync call without mutating Manager.
type SyncOptions struct {
	FullScan        bool
	PrefetchWorkers int   // Default: 4 (clamped [1, 8])
	MaxPrefetchRAM  int64 // Default: 32 MiB byte-bounded sliding window
	ApplyBatchSize  int   // Default: 32 events per SQLite txn
	OnProgress      func(SyncProgress)
}

const (
	defaultSyncPrefetchWorkers = 4
	maxSyncPrefetchWorkers     = 8
	defaultSyncMaxPrefetchRAM  = int64(32 * 1024 * 1024)
	defaultSyncApplyBatchSize  = 32
	defaultSyncApplyBatchOps   = 2000
	defaultSyncListWorkers     = 4
)

func (o SyncOptions) normalize() SyncOptions {
	if o.PrefetchWorkers <= 0 {
		o.PrefetchWorkers = defaultSyncPrefetchWorkers
	} else if o.PrefetchWorkers > maxSyncPrefetchWorkers {
		o.PrefetchWorkers = maxSyncPrefetchWorkers
	}
	if o.MaxPrefetchRAM <= 0 {
		o.MaxPrefetchRAM = defaultSyncMaxPrefetchRAM
	}
	if o.ApplyBatchSize <= 0 {
		o.ApplyBatchSize = defaultSyncApplyBatchSize
	}
	return o
}

func (o SyncOptions) emit(p SyncProgress) {
	if o.OnProgress != nil {
		o.OnProgress(p)
	}
}

// SyncResult summarizes one Pull -> Merge -> Outbox Push sync pass.
type SyncResult struct {
	SnapshotsMerged int
	EventsApplied   int
	EventsPushed    int
	Quarantined     int
	Conflicts       []TreeConflict
	Warnings        []string
}

// SyncPull bootstraps/merges non-dominated snapshots and replays all un-applied
// remote events (including OpBlobState) WITHOUT flushing local outbox_events.
func (m *Manager) SyncPull(ctx context.Context) (SyncResult, error) {
	return m.SyncPullWithOptions(ctx, SyncOptions{})
}

// SyncPullWithOptions runs SyncPull with immutable per-call SyncOptions.
func (m *Manager) SyncPullWithOptions(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return SyncResult{}, err
	}
	defer lk.Release()
	return m.SyncPullWithLockHeldOptions(ctx, opts)
}

// SyncPullWithLockHeld runs SyncPull assuming the caller already holds manifest.lock.
func (m *Manager) SyncPullWithLockHeld(ctx context.Context) (SyncResult, error) {
	return m.SyncPullWithLockHeldOptions(ctx, SyncOptions{})
}

// SyncPullWithLockHeldOptions runs SyncPull with immutable per-call SyncOptions
// assuming the caller already holds manifest.lock.
func (m *Manager) SyncPullWithLockHeldOptions(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	opts = opts.normalize()
	var res SyncResult

	opts.emit(SyncProgress{Phase: SyncPhaseListVolumes, Message: "listing meta volumes"})
	allVols, err := m.Store.ListVolumes(ctx, MetaTagPrefix)
	if err != nil {
		return res, err
	}
	var snapVols, eventVols []storage.VolumeInfo
	for _, v := range allVols {
		if v.Tag == VaultTag {
			continue
		}
		if strings.HasPrefix(v.Tag, SnapTagPrefix) {
			snapVols = append(snapVols, v)
		} else {
			eventVols = append(eventVols, v)
		}
	}

	bs := snapshotBootstrapper{store: m.Store, keyring: m.Keyring, idx: m.Index}
	snapsMerged, err := bs.bootstrap(ctx, snapVols, opts)
	if err != nil {
		return res, err
	}
	res.SnapshotsMerged = snapsMerged

	rep := eventReplayer{
		store:   m.Store,
		keyring: m.Keyring,
		idx:     m.Index,
		maxDrft: m.maxDrift(),
		now:     m.now,
	}
	applied, quarantined, warnings, err := rep.replay(ctx, eventVols, opts)
	if err != nil {
		return res, err
	}
	res.EventsApplied = applied
	res.Quarantined = quarantined
	res.Warnings = warnings

	conflicts, err := m.Index.Entries().ValidateTreeConflicts()
	if err != nil {
		return res, err
	}
	res.Conflicts = conflicts
	return res, nil
}

// FlushOutbox uploads all pending durable local outbox events in seq order.
func (m *Manager) FlushOutbox(ctx context.Context) (int, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return 0, err
	}
	defer lk.Release()
	fl := outboxFlusher{store: m.Store, keyring: m.Keyring, idx: m.Index, deviceID: m.DeviceID}
	return fl.flush(ctx)
}

// Sync runs SyncPull followed by FlushOutbox so remote OpBlobState updates are
// always observed before any queued offline outbox event is published.
func (m *Manager) Sync(ctx context.Context) (SyncResult, error) {
	return m.SyncWithOptions(ctx, SyncOptions{})
}

// SyncWithOptions runs Sync with immutable per-call SyncOptions.
func (m *Manager) SyncWithOptions(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return SyncResult{}, err
	}
	defer lk.Release()
	return m.SyncWithLockHeldOptions(ctx, opts)
}

// SyncWithLockHeld runs SyncPull then FlushOutbox assuming manifest.lock is held.
func (m *Manager) SyncWithLockHeld(ctx context.Context) (SyncResult, error) {
	return m.SyncWithLockHeldOptions(ctx, SyncOptions{})
}

// SyncWithLockHeldOptions runs SyncPull then FlushOutbox with immutable options
// assuming manifest.lock is held.
func (m *Manager) SyncWithLockHeldOptions(ctx context.Context, opts SyncOptions) (SyncResult, error) {
	opts = opts.normalize()
	res, err := m.SyncPullWithLockHeldOptions(ctx, opts)
	if err != nil {
		return res, err
	}
	opts.emit(SyncProgress{Phase: SyncPhaseOutbox, Message: "flushing outbox"})
	fl := outboxFlusher{store: m.Store, keyring: m.Keyring, idx: m.Index, deviceID: m.DeviceID}
	pushed, err := fl.flush(ctx)
	if err != nil {
		return res, err
	}
	res.EventsPushed = pushed
	return res, nil
}

func MetaVolumeTagPrefix(devID string) string {
	return fmt.Sprintf("meta-%s-", devID)
}

func pickActiveMetaVolume(ctx context.Context, store storage.BlobStore, prefix string, maxAssets int) (string, error) {
	vols, err := store.ListVolumes(ctx, prefix)
	if err != nil {
		return "", err
	}
	maxNum := 0
	var activeTag string
	activeCount := 0
	for _, v := range vols {
		numStr := strings.TrimPrefix(v.Tag, prefix)
		num, err := strconv.Atoi(numStr)
		if err != nil {
			continue
		}
		if num > maxNum {
			maxNum = num
			activeTag = v.Tag
			activeCount = v.AssetCount
		}
	}
	if maxNum == 0 {
		tag := fmt.Sprintf("%s%05d", prefix, 1)
		if _, err := store.EnsureVolume(ctx, tag); err != nil {
			return "", err
		}
		return tag, nil
	}
	if activeCount >= maxAssets {
		tag := fmt.Sprintf("%s%05d", prefix, maxNum+1)
		if _, err := store.EnsureVolume(ctx, tag); err != nil {
			return "", err
		}
		return tag, nil
	}
	return activeTag, nil
}

func writeFileAtomic(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-evt-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
