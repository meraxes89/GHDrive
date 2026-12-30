package volume

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// TestRegression_OldBlobJustDeletedTwoPhaseGrace proves an old blob uploaded
// 30 days ago and deleted 10 seconds ago is NOT swept immediately; it goes
// through Phase 1 (retiring) first and is swept only after BlobRetireGrace.
func TestRegression_OldBlobJustDeletedTwoPhaseGrace(t *testing.T) {
	ctx := context.Background()
	t0 := time.Unix(1700000000, 0)
	curNow := t0
	store, kr, mgr := setupTestEnv(t, t0)
	mgr.Now = func() time.Time { return curNow }
	mgr.MaxClockDrift = 60 * 24 * time.Hour

	blobID, encSize := putEncryptedBlob(t, store, kr, "vol-devA-00001", []byte("old-important-file"))
	_, _, err := mgr.CommitBatch(ctx, []manifest.EventOp{{
		Kind:        manifest.OpPut,
		Path:        "old.txt",
		EntryKind:   manifest.KindFile,
		Size:        18,
		ContentHash: blobID,
		ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
		Refs:        []pack.BlobRef{{BlobID: blobID, Length: 18}},
		InlineBlobs: []manifest.BlobRecord{{
			BlobID: blobID, ReleaseTag: "vol-devA-00001", EncSize: encSize, PlainSize: 18,
			Kind: manifest.BlobStandalone, CreatedHLC: manifest.HLC{WallMS: t0.UnixMilli()}, DeviceID: "devA",
		}},
	}})
	if err != nil {
		t.Fatalf("put old.txt: %v", err)
	}

	// Delete file 30 days later.
	curNow = t0.Add(30 * 24 * time.Hour)
	if _, _, err := mgr.CommitBatch(ctx, []manifest.EventOp{{Kind: manifest.OpDelete, Path: "old.txt"}}); err != nil {
		t.Fatalf("delete old.txt: %v", err)
	}

	// GC 10 seconds later MUST only retire (NOT delete remotely).
	curNow = curNow.Add(10 * time.Second)
	plan1, err := RunGC(ctx, mgr, GCOptions{Execute: true, Now: func() time.Time { return curNow }})
	if err != nil {
		t.Fatalf("GC phase 1: %v", err)
	}
	if plan1.Retired != 1 || plan1.Deleted != 0 {
		t.Fatalf("expected 1 retired & 0 deleted in phase 1, got %+v", plan1)
	}
	if _, err := store.Head(ctx, "vol-devA-00001", FormatDataAssetName(blobID)); err != nil {
		t.Fatalf("blob must still exist remotely after phase 1 retire: %v", err)
	}

	// GC 1 day later (still < 7d retire grace): MUST still NOT delete.
	curNow = curNow.Add(24 * time.Hour)
	planMid, err := RunGC(ctx, mgr, GCOptions{Execute: true, SkipSync: true, Now: func() time.Time { return curNow }})
	if err != nil || planMid.Deleted != 0 {
		t.Fatalf("expected 0 deleted before grace expires, got %+v err=%v", planMid, err)
	}

	// GC 7 days + 1 min after retiring: MUST sweep remotely and mark deleted.
	curNow = curNow.Add(7 * 24 * time.Hour)
	plan2, err := RunGC(ctx, mgr, GCOptions{Execute: true, SkipSync: true, Now: func() time.Time { return curNow }})
	if err != nil || plan2.Deleted != 1 {
		t.Fatalf("expected 1 swept in phase 2, got %+v err=%v", plan2, err)
	}
	if _, err := store.Head(ctx, "vol-devA-00001", FormatDataAssetName(blobID)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected blob deleted remotely after sweep, err=%v", err)
	}
	locs, _ := mgr.Index.Entries().GetBlobLocations(blobID)
	if len(locs) != 1 || locs[0].GCState != manifest.BlobGCDeleted {
		t.Fatalf("expected blob_locations marked deleted, got %+v", locs)
	}
}

// TestRegression_CancelRetireWhenRefReappears verifies a retiring blob whose
// live reference returns is canceled back to live instead of swept.
func TestRegression_CancelRetireWhenRefReappears(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	store, kr, mgr := setupTestEnv(t, now)

	blobID, encSize := putEncryptedBlob(t, store, kr, "vol-devA-00001", []byte("revive-me"))
	_, _, _ = mgr.CommitBatch(ctx, []manifest.EventOp{{
		Kind: manifest.OpPut, Path: "f.txt", EntryKind: manifest.KindFile, Size: 9, ContentHash: blobID,
		ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: blobID, Length: 9}},
		InlineBlobs: []manifest.BlobRecord{{BlobID: blobID, ReleaseTag: "vol-devA-00001", EncSize: encSize, PlainSize: 9, CreatedHLC: manifest.HLC{WallMS: now.UnixMilli()}, DeviceID: "devA"}},
	}})
	_, _, _ = mgr.CommitBatch(ctx, []manifest.EventOp{{Kind: manifest.OpDelete, Path: "f.txt"}})
	_, err := RunGC(ctx, mgr, GCOptions{Execute: true, Now: func() time.Time { return now.Add(time.Second) }})
	if err != nil {
		t.Fatalf("retire GC: %v", err)
	}

	// Re-reference the retiring blob via a new file.
	_, _, _ = mgr.CommitBatch(ctx, []manifest.EventOp{{
		Kind: manifest.OpPut, Path: "f_restored.txt", EntryKind: manifest.KindFile, Size: 9, ContentHash: blobID,
		ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: blobID, Length: 9}},
	}})
	plan, err := RunGC(ctx, mgr, GCOptions{Execute: true, SkipSync: true, Now: func() time.Time { return now.Add(2 * time.Second) }})
	if err != nil || plan.Canceled != 1 {
		t.Fatalf("expected ActionCancelRetire (canceled=1), got %+v err=%v", plan, err)
	}
	locs, _ := mgr.Index.Entries().GetBlobLocations(blobID)
	if len(locs) != 1 || locs[0].GCState != manifest.BlobGCLive {
		t.Fatalf("expected blob restored to live, got %+v", locs)
	}
}

// TestRegression_DoneChunksProtectedAndQuarantineBlocksGC proves in-progress
// transfer_queue.done_chunks_blob entries survive GC and quarantined events block GC.
func TestRegression_DoneChunksProtectedAndQuarantineBlocksGC(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	store, kr, mgr := setupTestEnv(t, now)

	blobID, encSize := putEncryptedBlob(t, store, kr, "vol-devA-00001", []byte("chunk-in-progress"))
	_, _, _ = mgr.CommitBatch(ctx, []manifest.EventOp{{
		Kind: manifest.OpBlobState, BlobID: blobID, ReleaseTag: "vol-devA-00001", BlobState: manifest.BlobGCLive,
	}})
	_ = encSize
	doneBlob := manifest.EncodeRefs([]pack.BlobRef{{BlobID: blobID, Length: 17}})
	if err := mgr.Index.Transfers().AddBlobs("/tmp/big.iso", "big.iso", "chunking", nil, doneBlob); err != nil {
		t.Fatalf("AddTransferQueueBlobs: %v", err)
	}

	plan, err := RunGC(ctx, mgr, GCOptions{Execute: true, SkipSync: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if plan.Retired != 0 || plan.Deleted != 0 {
		t.Fatalf("done_chunks_blob was NOT protected by GC: %+v", plan)
	}

	// Quarantine an event -> GC MUST block with ErrGCBlocked.
	_ = mgr.Index.Quarantine().Record(manifest.QuarantinedEvent{
		AssetName: "evt_future", ReleaseTag: "meta-rogue-00001", DeviceID: "rogue", Seq: 1,
		HLC: manifest.HLC{WallMS: now.Add(48 * time.Hour).UnixMilli()}, Reason: "future_clock", DetectedAt: now.Unix(),
	})
	if _, err := RunGC(ctx, mgr, GCOptions{Execute: true, SkipSync: true, Now: func() time.Time { return now }}); !errors.Is(err, ErrGCBlocked) {
		t.Fatalf("expected ErrGCBlocked when quarantined_events non-empty, got %v", err)
	}
}

// TestRegression_RemoteActiveVolumeProtected verifies GC deletes sealed empty
// vol-devB-00002 while strictly keeping highest-numbered vol-devB-00003.
func TestRegression_RemoteActiveVolumeProtected(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	store, _, mgr := setupTestEnv(t, now)

	_, _ = store.EnsureVolume(ctx, "vol-devB-00002")
	_, _ = store.EnsureVolume(ctx, "vol-devB-00003")

	plan, err := RunGC(ctx, mgr, GCOptions{Execute: true, SkipSync: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if plan.Deleted != 1 {
		t.Fatalf("expected exactly 1 empty sealed volume deleted, got %+v", plan)
	}
	vols, _ := store.ListVolumes(ctx, "vol-devB-")
	if len(vols) != 1 || vols[0].Tag != "vol-devB-00003" {
		t.Fatalf("expected only vol-devB-00003 surviving, got %+v", vols)
	}
	_ = bytes.Equal
}
