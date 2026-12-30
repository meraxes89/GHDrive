package manifest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
)

type countingListStore struct {
	storage.BlobStore
	listVolCalls atomic.Int64
}

func (c *countingListStore) ListVolumes(ctx context.Context, prefix string) ([]storage.VolumeInfo, error) {
	c.listVolCalls.Add(1)
	return c.BlobStore.ListVolumes(ctx, prefix)
}

func TestSyncPullSingleListVolumesAndBatchedApply(t *testing.T) {
	ctx := context.Background()
	baseStore, kr := newTestStoreAndVault(t)
	cStore := &countingListStore{BlobStore: baseStore}
	stateDir := t.TempDir()
	idx, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	now := time.Now()
	mgr := &Manager{
		Store:    cStore,
		Keyring:  kr,
		Index:    idx,
		StateDir: stateDir,
		DeviceID: "dev01",
		Now:      func() time.Time { return now },
	}

	// Publish 40 events across 2 volumes (triggers batched SQLite apply across 32+8).
	for i := 1; i <= 40; i++ {
		var bid [32]byte
		bid[0] = byte(i)
		sz := int64(i * 10)
		_, _, err := mgr.CommitBatch(ctx, []EventOp{{
			Kind:      OpPut,
			Path:      fmt.Sprintf("dir/f_%02d.txt", i),
			EntryKind: KindFile,
			Size:      sz,
			Mode:      0o644,
			ModTimeNS: now.UnixNano(),
			Refs:      []pack.BlobRef{{BlobID: bid, Offset: 0, Length: sz}},
		}})
		if err != nil {
			t.Fatalf("CommitBatch %d: %v", i, err)
		}
	}

	// Fresh second device index syncing from the same remote store.
	stateDir2 := t.TempDir()
	idx2, err := OpenIndex(stateDir2)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()

	cStore.listVolCalls.Store(0)
	mgr2 := &Manager{
		Store:    cStore,
		Keyring:  kr,
		Index:    idx2,
		StateDir: stateDir2,
		DeviceID: "dev02",
		Now:      func() time.Time { return now },
	}

	var mu sync.Mutex
	seenPhases := make(map[SyncPhase]bool)
	sr, err := mgr2.SyncPullWithOptions(ctx, SyncOptions{
		PrefetchWorkers: 4,
		ApplyBatchSize:  16,
		OnProgress: func(p SyncProgress) {
			mu.Lock()
			seenPhases[p.Phase] = true
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("SyncPullWithOptions: %v", err)
	}
	if sr.EventsApplied != 40 {
		t.Fatalf("expected 40 applied events, got %d", sr.EventsApplied)
	}
	if got := cStore.listVolCalls.Load(); got != 1 {
		t.Fatalf("expected ListVolumes called exactly once, got %d", got)
	}
	for _, ph := range []SyncPhase{SyncPhaseListVolumes, SyncPhaseScanVolumes, SyncPhaseReplay} {
		if !seenPhases[ph] {
			t.Fatalf("expected progress phase %q, saw %+v", ph, seenPhases)
		}
	}
}
