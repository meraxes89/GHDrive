package volume

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/zeebo/blake3"
)

func setupTestEnv(t *testing.T, now time.Time) (storage.BlobStore, *crypto.Keyring, *manifest.Manager) {
	t.Helper()
	store, err := storage.NewLocalFSStore(t.TempDir(), storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	_, kr, err := manifest.InitVault(context.Background(), store, []byte("test-passphrase-123"), crypto.KDFParams{
		Time: 2, MemoryKiB: 32 * 1024, Threads: 1,
	})
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	t.Cleanup(kr.Close)

	stateDir := t.TempDir()
	idx, err := manifest.OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	mgr := &manifest.Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idx,
		StateDir: stateDir,
		DeviceID: "devA",
		Now:      func() time.Time { return now },
	}
	return store, kr, mgr
}

func putEncryptedBlob(t *testing.T, store storage.BlobStore, kr *crypto.Keyring, volTag string, plaintext []byte) ([32]byte, int64) {
	t.Helper()
	ctx := context.Background()
	ek, err := kr.Current()
	if err != nil {
		t.Fatalf("kr.Current: %v", err)
	}
	var blobID [32]byte
	h, _ := blake3.NewKeyed(ek.HashKey[:])
	_, _ = h.Write(plaintext)
	h.Sum(blobID[:0])

	var enc bytes.Buffer
	ew, err := crypto.NewEncryptWriter(&enc, kr, crypto.EncryptOptions{
		Purpose:      crypto.PurposeData,
		ContextID:    blobID,
		PlaintextLen: uint64(len(plaintext)),
	})
	if err != nil {
		t.Fatalf("NewEncryptWriter: %v", err)
	}
	_, _ = ew.Write(plaintext)
	if err := ew.Close(); err != nil {
		t.Fatalf("ew.Close: %v", err)
	}

	_, err = store.EnsureVolume(ctx, volTag)
	if err != nil {
		t.Fatalf("EnsureVolume: %v", err)
	}
	name := FormatDataAssetName(blobID)
	ai, err := store.Put(ctx, volTag, name, bytes.NewReader(enc.Bytes()), storage.PutOptions{Size: int64(enc.Len())})
	if err != nil {
		t.Fatalf("store.Put: %v", err)
	}
	return blobID, ai.Size
}

func TestNamingParsing(t *testing.T) {
	tag, err := FormatVolumeTag("laptop-01", 42)
	if err != nil || tag != "vol-laptop-01-00042" {
		t.Fatalf("FormatVolumeTag = (%q, %v)", tag, err)
	}
	prefix, dev, seq, ok := ParseVolumeTag("vol-laptop-01-00042")
	if !ok || prefix != "vol-" || dev != "laptop-01" || seq != 42 {
		t.Fatalf("ParseVolumeTag failed: %q %q %d %v", prefix, dev, seq, ok)
	}
	prefix, dev, seq, ok = ParseVolumeTag("meta-snap-00003")
	if !ok || prefix != "meta-snap-" || dev != "snap" || seq != 3 {
		t.Fatalf("ParseVolumeTag snap failed: %q %q %d %v", prefix, dev, seq, ok)
	}
	if _, _, _, ok := ParseVolumeTag("meta-vault"); ok {
		t.Fatalf("meta-vault should not parse as numbered volume")
	}

	var id [32]byte
	id[0] = 0xab
	name := FormatDataAssetName(id)
	got, ok := ParseDataAssetName(name)
	if !ok || got != id {
		t.Fatalf("ParseDataAssetName roundtrip failed")
	}
	if _, ok := ParseDataAssetName("c_AB.enc"); ok {
		t.Fatalf("expected invalid asset name rejected")
	}
}

func TestAllocatorConcurrentRolloverAndAmbiguous(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocalFSStore(t.TempDir(), storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	defer store.Close()

	alloc, err := NewAllocator(store, AllocatorConfig{DeviceID: "devA", SoftCap: 10})
	if err != nil {
		t.Fatalf("NewAllocator: %v", err)
	}
	if err := alloc.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 16
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			slot, err := alloc.Reserve(ctx)
			if err != nil {
				t.Errorf("Reserve %d: %v", i, err)
				return
			}
			// Double-release must be idempotent.
			if i%5 == 0 {
				slot.Release(OutcomeAmbiguous)
				slot.Release(OutcomeFailed)
			} else {
				slot.Release(OutcomeCommitted)
				slot.Release(OutcomeCommitted)
			}
		}(i)
	}
	wg.Wait()

	c1, f1, u1 := alloc.Snapshot("vol-devA-00001")
	c2, f2, u2 := alloc.Snapshot("vol-devA-00002")
	if f1 != 0 || f2 != 0 {
		t.Fatalf("leaked inFlight slots: v1=%d v2=%d", f1, f2)
	}
	if c1+u1+c2+u2 != workers {
		t.Fatalf("expected total accounted slots %d, got v1(%d,%d)+v2(%d,%d)", workers, c1, u1, c2, u2)
	}
	if c1+u1 > 10 {
		t.Fatalf("vol-devA-00001 exceeded softCap 10: %d+%d", c1, u1)
	}
}

func TestAuditFastAndDeepAndStatus(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	store, kr, mgr := setupTestEnv(t, now)

	data := bytes.Repeat([]byte("ghdrive-audit-data"), 256)
	blobID, encSize := putEncryptedBlob(t, store, kr, "vol-devA-00001", data)
	// Also upload an unrecognized asset that fsck flags as unknown_asset.
	_, _ = store.Put(ctx, "vol-devA-00001", "notes_backup.txt", bytes.NewReader([]byte("keep")), storage.PutOptions{Size: 4})

	_, _, err := mgr.CommitBatch(ctx, []manifest.EventOp{{
		Kind:        manifest.OpPut,
		Path:        "a.bin",
		EntryKind:   manifest.KindFile,
		Size:        int64(len(data)),
		ContentHash: blobID,
		ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
		Refs:        []pack.BlobRef{{BlobID: blobID, Offset: 0, Length: int64(len(data))}},
		InlineBlobs: []manifest.BlobRecord{{
			BlobID:     blobID,
			ReleaseTag: "vol-devA-00001",
			EncSize:    encSize,
			PlainSize:  int64(len(data)),
			Kind:       manifest.BlobStandalone,
			CreatedHLC: manifest.HLC{WallMS: now.UnixMilli()},
			DeviceID:   "devA",
		}},
	}})
	if err != nil {
		t.Fatalf("CommitBatch: %v", err)
	}

	rep, err := RunAudit(ctx, mgr, AuditOptions{Deep: true})
	if err != nil {
		t.Fatalf("RunAudit: %v", err)
	}
	if rep.HasCritical() {
		t.Fatalf("expected no critical findings, got %+v", rep.Findings)
	}
	if rep.BlobsChecked != 1 {
		t.Fatalf("expected 1 blob checked, got %d", rep.BlobsChecked)
	}
	sawUnknown := false
	for _, f := range rep.Findings {
		if f.Code == "unknown_asset" {
			sawUnknown = true
		}
	}
	if !sawUnknown {
		t.Fatalf("expected unknown_asset warning for notes_backup.txt, got %+v", rep.Findings)
	}

	st, err := ComputeStatus(ctx, mgr)
	if err != nil {
		t.Fatalf("ComputeStatus: %v", err)
	}
	if st.LiveFiles != 1 || st.LogicalBytes != int64(len(data)) || st.LiveEncBytes != encSize {
		t.Fatalf("unexpected status report: %+v", st)
	}

	// Ensure RepairMissingLocations is a no-op when everything is healthy.
	rr, err := RepairMissingLocations(ctx, mgr)
	if err != nil || rr.Repaired != 0 {
		t.Fatalf("unexpected repair result: %+v err=%v", rr, err)
	}
	_ = io.Discard
}
