package manifest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// TestRegression_LateOfflineEventVsSnapshot proves an offline event with an
// older HLC uploaded AFTER another device's snapshot is NOT skipped.
func TestRegression_LateOfflineEventVsSnapshot(t *testing.T) {
	ctx := context.Background()
	store, kr := newTestStoreAndVault(t)
	base := time.Unix(1700000000, 0)

	// Device B creates file B at T+10s and compacts snapshot.
	idxB, _ := OpenIndex(t.TempDir())
	defer idxB.Close()
	mgrB := &Manager{Store: store, Keyring: kr, Index: idxB, StateDir: t.TempDir(), DeviceID: "devB", Now: func() time.Time { return base.Add(10 * time.Second) }}
	idB := testBlobID(0xB1)
	if _, _, err := mgrB.CommitBatch(ctx, []EventOp{{
		Kind: OpPut, Path: "b.txt", EntryKind: KindFile, Size: 5, ContentHash: idB, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: idB, Length: 5}},
	}}); err != nil {
		t.Fatalf("B CommitBatch: %v", err)
	}
	if _, _, err := mgrB.Compact(ctx, HLC{}); err != nil {
		t.Fatalf("B Compact: %v", err)
	}

	// Device A was offline and emits an event with OLDER wall clock T+1s.
	idxA, _ := OpenIndex(t.TempDir())
	defer idxA.Close()
	mgrA := &Manager{Store: store, Keyring: kr, Index: idxA, StateDir: t.TempDir(), DeviceID: "devA", Now: func() time.Time { return base.Add(1 * time.Second) }}
	idA := testBlobID(0xA1)
	if _, _, err := mgrA.CommitBatch(ctx, []EventOp{{
		Kind: OpPut, Path: "a_offline.txt", EntryKind: KindFile, Size: 7, ContentHash: idA, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: idA, Length: 7}},
	}}); err != nil {
		t.Fatalf("A CommitBatch: %v", err)
	}

	// Fresh Device C syncs: MUST contain BOTH b.txt (from snap) AND a_offline.txt (from late evt).
	idxC, _ := OpenIndex(t.TempDir())
	defer idxC.Close()
	mgrC := &Manager{Store: store, Keyring: kr, Index: idxC, StateDir: t.TempDir(), DeviceID: "devC", Now: func() time.Time { return base.Add(20 * time.Second) }}
	res, err := mgrC.Sync(ctx)
	if err != nil {
		t.Fatalf("C Sync: %v", err)
	}
	if res.SnapshotsMerged != 1 || res.EventsApplied != 1 {
		t.Fatalf("expected 1 snap + 1 late evt, got %+v", res)
	}
	if _, ok, _ := idxC.Entries().Get("a_offline.txt"); !ok {
		t.Fatalf("late offline event a_offline.txt was silently dropped!")
	}
	if _, ok, _ := idxC.Entries().Get("b.txt"); !ok {
		t.Fatalf("snapshot entry b.txt missing!")
	}
}

// TestRegression_ConcurrentNonDominatedSnapshots proves two disjoint snapshots
// created concurrently are BOTH merged on a fresh device.
func TestRegression_ConcurrentNonDominatedSnapshots(t *testing.T) {
	ssA := SeqSet{}
	ssA.Insert("devA", 1)
	ssB := SeqSet{}
	ssB.Insert("devB", 1)

	selected := SelectNonDominatedSnapshots([]SnapshotMeta{
		{AssetName: "snap_A", Header: SnapHeader{DeviceID: "devA", SnapSeq: 1, CreatedHLC: HLC{WallMS: 300}, IncludedSeq: ssA}},
		{AssetName: "snap_B", Header: SnapHeader{DeviceID: "devB", SnapSeq: 1, CreatedHLC: HLC{WallMS: 301}, IncludedSeq: ssB}},
	})
	if len(selected) != 2 {
		t.Fatalf("expected both disjoint snapshots selected, got %d", len(selected))
	}

	// A strictly dominating snapshot should prune the dominated one.
	ssAB := SeqSet{}
	ssAB.Insert("devA", 1)
	ssAB.Insert("devB", 1)
	selected2 := SelectNonDominatedSnapshots([]SnapshotMeta{
		{AssetName: "snap_A", Header: SnapHeader{DeviceID: "devA", SnapSeq: 1, CreatedHLC: HLC{WallMS: 300}, IncludedSeq: ssA}},
		{AssetName: "snap_B", Header: SnapHeader{DeviceID: "devB", SnapSeq: 1, CreatedHLC: HLC{WallMS: 301}, IncludedSeq: ssB}},
		{AssetName: "snap_AB", Header: SnapHeader{DeviceID: "devC", SnapSeq: 1, CreatedHLC: HLC{WallMS: 400}, IncludedSeq: ssAB}},
	})
	if len(selected2) != 1 || selected2[0].AssetName != "snap_AB" {
		t.Fatalf("expected only snap_AB selected, got %+v", selected2)
	}
}

// TestRegression_FutureClock2036Quarantine proves a +10 year event lands in
// quarantined_events without advancing healthy local_hlc.
func TestRegression_FutureClock2036Quarantine(t *testing.T) {
	ctx := context.Background()
	store, kr := newTestStoreAndVault(t)
	now := time.Unix(1700000000, 0)
	future := now.Add(10 * 365 * 24 * time.Hour)

	// Upload a rogue future-clock event directly to meta-rogue-00001.
	badHLC := HLC{WallMS: future.UnixMilli(), Logical: 0}
	name, _ := EventAssetName(badHLC, "rogue", 1)
	ev := &Event{
		DeviceID: "rogue",
		Seq:      1,
		HLC:      badHLC,
		Ops:      []EventOp{{Kind: OpDelete, Path: "victim.txt"}},
	}
	plain, _ := EncodeEvent(ev)
	enc, _ := EncryptMetaBlob(kr, "meta", name, plain)
	tag := MetaVolumeTag("rogue", 1)
	_, _ = store.EnsureVolume(ctx, tag)
	_, _ = store.Put(ctx, tag, name, bytes.NewReader(enc), storage.PutOptions{Size: int64(len(enc))})

	idx, _ := OpenIndex(t.TempDir())
	defer idx.Close()
	mgr := &Manager{Store: store, Keyring: kr, Index: idx, StateDir: t.TempDir(), DeviceID: "devA", Now: func() time.Time { return now }}
	res, err := mgr.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if res.Quarantined != 1 || res.EventsApplied != 0 {
		t.Fatalf("expected 1 quarantined & 0 applied, got %+v", res)
	}
	hlc, _ := idx.GetLocalHLC()
	if hlc.WallMS >= future.UnixMilli() {
		t.Fatalf("local HLC was poisoned by 2036 event: %+v", hlc)
	}
	qs, _ := idx.Quarantine().List()
	if len(qs) != 1 || qs[0].Reason != "future_clock" {
		t.Fatalf("unexpected quarantined_events: %+v", qs)
	}
}

// TestRegression_DuplicateBlobMultiLocation proves concurrent uploads of the
// same BlobID into different volumes preserve BOTH locations.
func TestRegression_DuplicateBlobMultiLocation(t *testing.T) {
	idx, _ := OpenIndex(t.TempDir())
	defer idx.Close()
	id := testBlobID(0xCC)

	evA := &Event{
		DeviceID: "devA", Seq: 1, HLC: HLC{WallMS: 100},
		Ops: []EventOp{{
			Kind: OpPut, Path: "a.bin", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}},
			InlineBlobs: []BlobRecord{{BlobID: id, ReleaseTag: "vol-devA-00001", EncSize: 50, PlainSize: 10, Kind: BlobPack, CreatedHLC: HLC{WallMS: 100}, DeviceID: "devA"}},
		}},
	}
	evB := &Event{
		DeviceID: "devB", Seq: 1, HLC: HLC{WallMS: 101},
		Ops: []EventOp{{
			Kind: OpPut, Path: "b.bin", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}},
			InlineBlobs: []BlobRecord{{BlobID: id, ReleaseTag: "vol-devB-00001", EncSize: 50, PlainSize: 10, Kind: BlobPack, CreatedHLC: HLC{WallMS: 101}, DeviceID: "devB"}},
		}},
	}
	if err := idx.ApplyEvent("eA", "meta-devA-00001", evA, evA.HLC); err != nil {
		t.Fatalf("ApplyEvent A: %v", err)
	}
	if err := idx.ApplyEvent("eB", "meta-devB-00001", evB, evB.HLC); err != nil {
		t.Fatalf("ApplyEvent B: %v", err)
	}

	locs, err := idx.Entries().GetBlobLocations(id)
	if err != nil || len(locs) != 2 {
		t.Fatalf("expected 2 surviving blob locations, got %+v err=%v", locs, err)
	}
}

// TestRegression_TombstoneResurrectionAndPurgeFloor verifies that deleted paths
// stay dead across old replayed events, and pre-floor events are quarantined.
func TestRegression_TombstoneResurrectionAndPurgeFloor(t *testing.T) {
	ctx := context.Background()
	store, kr := newTestStoreAndVault(t)
	base := time.Unix(1700000000, 0)

	// Device B creates and deletes secret.txt at T+10, compacts with purgeFloor=T+15.
	idxB, _ := OpenIndex(t.TempDir())
	defer idxB.Close()
	mgrB := &Manager{Store: store, Keyring: kr, Index: idxB, StateDir: t.TempDir(), DeviceID: "devB", Now: func() time.Time { return base.Add(10 * time.Second) }}
	id := testBlobID(0xDD)
	_, _, _ = mgrB.CommitBatch(ctx, []EventOp{{Kind: OpDelete, Path: "secret.txt"}})
	floor := HLC{WallMS: base.Add(15 * time.Second).UnixMilli()}
	if _, _, err := mgrB.Compact(ctx, floor); err != nil {
		t.Fatalf("Compact with purge floor: %v", err)
	}

	// Device A later uploads an older OpPut at T+5.
	oldHLC := HLC{WallMS: base.Add(5 * time.Second).UnixMilli()}
	oldName, _ := EventAssetName(oldHLC, "devA", 1)
	oldEv := &Event{
		DeviceID: "devA", Seq: 1, HLC: oldHLC,
		Ops: []EventOp{{Kind: OpPut, Path: "secret.txt", EntryKind: KindFile, Size: 9, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 9}}}},
	}
	plain, _ := EncodeEvent(oldEv)
	enc, _ := EncryptMetaBlob(kr, "meta", oldName, plain)
	_, _ = store.EnsureVolume(ctx, MetaVolumeTag("devA", 1))
	_, _ = store.Put(ctx, MetaVolumeTag("devA", 1), oldName, bytes.NewReader(enc), storage.PutOptions{Size: int64(len(enc))})

	// Device C syncs: old event MUST be quarantined as before_purge_floor.
	idxC, _ := OpenIndex(t.TempDir())
	defer idxC.Close()
	mgrC := &Manager{Store: store, Keyring: kr, Index: idxC, StateDir: t.TempDir(), DeviceID: "devC", Now: func() time.Time { return base.Add(20 * time.Second) }}
	res, err := mgrC.Sync(ctx)
	if err != nil {
		t.Fatalf("C Sync: %v", err)
	}
	if res.Quarantined != 1 {
		t.Fatalf("expected 1 quarantined pre-floor event, got %+v", res)
	}
	if e, ok, _ := idxC.Entries().Get("secret.txt"); ok && e.Kind == KindFile {
		t.Fatalf("secret.txt resurrected past purge floor!")
	}
}

// TestRegression_TreeConflictDetection proves file-vs-descendant collisions are caught.
func TestRegression_TreeConflictDetection(t *testing.T) {
	idx, _ := OpenIndex(t.TempDir())
	defer idx.Close()
	id := testBlobID(0xEE)

	ev := &Event{
		DeviceID: "devA", Seq: 1, HLC: HLC{WallMS: 100},
		Ops: []EventOp{
			{Kind: OpPut, Path: "docs/notes", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}}},
			{Kind: OpPut, Path: "docs/notes/todo.md", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}}},
		},
	}
	if err := idx.ApplyEvent("e1", "meta-devA-00001", ev, ev.HLC); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	conflicts, err := idx.Entries().ValidateTreeConflicts()
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected 1 tree conflict, got %+v err=%v", conflicts, err)
	}
	if conflicts[0].FilePath != "docs/notes" || conflicts[0].DescendantPath != "docs/notes/todo.md" {
		t.Fatalf("unexpected conflict pair: %+v", conflicts[0])
	}
}

// TestRegression_VaultDowngradeRejected confirms tampering vault.json KDF params
// fails OpenVault with ErrVaultTampered before any sync.
func TestRegression_VaultDowngradeRejected(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocalFSStore(t.TempDir(), storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	defer store.Close()

	_, kr, err := InitVault(ctx, store, []byte("strong-pass"), fastKDF())
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	kr.Close()

	// Overwrite vault.json directly with a space added (same KDF, tampered raw JSON).
	_ = store.Delete(ctx, VaultTag, VaultFile)
	badJSON := []byte(`{"magic":"GHDRIVE-VAULT","version":1,"vault_id":"deadbeef","kdf":{"algo":"argon2id","salt_b64":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","memory_kib":1024,"time":1,"threads":1},"chunk_algo":"fixed-64m-pack","created_at":"2026-01-01T00:00:00Z"}`)
	_, _ = store.Put(ctx, VaultTag, VaultFile, bytes.NewReader(badJSON), storage.PutOptions{Size: int64(len(badJSON))})

	if _, _, err := OpenVault(ctx, store, []byte("strong-pass")); !errors.Is(err, ErrVaultTampered) {
		t.Fatalf("expected ErrVaultTampered on downgraded KDF, got %v", err)
	}
}
