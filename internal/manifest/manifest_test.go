package manifest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
)

func fastKDF() crypto.KDFParams {
	return crypto.KDFParams{Time: 2, MemoryKiB: 32 * 1024, Threads: 1}
}

func newTestStoreAndVault(t *testing.T) (storage.BlobStore, *crypto.Keyring) {
	t.Helper()
	store, err := storage.NewLocalFSStore(t.TempDir(), storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	_, kr, err := InitVault(context.Background(), store, []byte("test-passphrase-123"), fastKDF())
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	t.Cleanup(kr.Close)
	return store, kr
}

func testBlobID(b byte) [32]byte {
	var id [32]byte
	id[0] = b
	id[31] = b ^ 0x5A
	return id
}

func TestHLCPackAndOverflow(t *testing.T) {
	// Verify MaxHLCWallMS keeps bit 63 clear so SQLite signed int64 stays >= 0.
	maxH := HLC{WallMS: MaxHLCWallMS, Logical: MaxHLCLogical}
	signed, err := maxH.PackInt64()
	if err != nil {
		t.Fatalf("max PackInt64: %v", err)
	}
	if signed < 0 {
		t.Fatalf("packed max HLC must be non-negative in SQLite signed int64, got %d", signed)
	}

	// Hex round-trip.
	h := HLC{WallMS: 1700000000123, Logical: 42}
	hx, err := h.Hex()
	if err != nil {
		t.Fatalf("Hex: %v", err)
	}
	got, err := ParseHLCHex(hx)
	if err != nil || got != h {
		t.Fatalf("ParseHLCHex = (%+v, %v), want %+v", got, err, h)
	}

	// Logical saturation.
	sat := HLC{WallMS: 1000, Logical: MaxHLCLogical}
	if _, err := Tick(sat, 1000); !errors.Is(err, ErrHLCOverflow) {
		t.Fatalf("expected ErrHLCOverflow on logical saturation, got %v", err)
	}
}

func TestSeqSetOperations(t *testing.T) {
	s := make(SeqSet)
	s.Insert("devA", 1)
	s.Insert("devA", 3)
	s.Insert("devA", 2) // coalesces to [1,3]
	if len(s["devA"]) != 1 || s["devA"][0] != (SeqRange{1, 3}) {
		t.Fatalf("expected coalesced [1,3], got %+v", s["devA"])
	}
	if !s.Contains("devA", 2) || s.Contains("devA", 4) {
		t.Fatalf("unexpected Contains result")
	}

	other := make(SeqSet)
	other.Insert("devA", 1)
	other.Insert("devA", 2)
	if !s.Dominates(other) || other.Dominates(s) {
		t.Fatalf("unexpected Dominates result")
	}
}

func TestEventCodecRoundTripAndGzip(t *testing.T) {
	ops := make([]EventOp, 0, 20)
	for i := 0; i < 20; i++ {
		id := testBlobID(byte(i + 1))
		ops = append(ops, EventOp{
			Kind:        OpPut,
			Path:        "dir/file_" + string(rune('a'+i)) + ".bin",
			EntryKind:   KindFile,
			Size:        1024,
			Mode:        0644,
			ModTimeNS:   1700000000000000000,
			ContentHash: id,
			ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
			Refs:        []pack.BlobRef{{BlobID: id, Offset: 0, Length: 1024}},
			InlineBlobs: []BlobRecord{{
				BlobID:     id,
				ReleaseTag: "vol-devA-00001",
				EncSize:    1200,
				PlainSize:  1024,
				Kind:       BlobPack,
				CreatedHLC: HLC{WallMS: 1000, Logical: 1},
				DeviceID:   "devA",
			}},
		})
	}
	ev := &Event{
		DeviceID: "devA",
		Seq:      7,
		HLC:      HLC{WallMS: 1000, Logical: 2},
		Ops:      ops,
	}
	enc, err := EncodeEvent(ev)
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}
	if enc[6]&FlagGzip == 0 {
		t.Fatalf("expected large event to set FlagGzip")
	}
	dec, err := DecodeEvent(enc)
	if err != nil {
		t.Fatalf("DecodeEvent: %v", err)
	}
	if len(dec.Ops) != len(ev.Ops) || dec.Seq != ev.Seq || dec.DeviceID != ev.DeviceID {
		t.Fatalf("decoded event mismatch: %+v", dec)
	}
}

func TestVaultInitOpenAndWrongPassphrase(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocalFSStore(t.TempDir(), storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	defer store.Close()

	if _, _, err := OpenVault(ctx, store, []byte("pw")); !errors.Is(err, ErrVaultNotInitialized) {
		t.Fatalf("expected ErrVaultNotInitialized, got %v", err)
	}

	vh, kr, err := InitVault(ctx, store, []byte("correct-horse-battery"), fastKDF())
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	kr.Close()

	if _, _, err := InitVault(ctx, store, []byte("again"), fastKDF()); !errors.Is(err, ErrVaultAlreadyExists) {
		t.Fatalf("expected ErrVaultAlreadyExists, got %v", err)
	}

	vh2, kr2, err := OpenVault(ctx, store, []byte("correct-horse-battery"))
	if err != nil {
		t.Fatalf("OpenVault: %v", err)
	}
	kr2.Close()
	if vh2.VaultID != vh.VaultID {
		t.Fatalf("VaultID mismatch: %s vs %s", vh2.VaultID, vh.VaultID)
	}

	if _, _, err := OpenVault(ctx, store, []byte("wrong-passphrase")); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("expected crypto.ErrAuthFailed on wrong passphrase, got %v", err)
	}
}

func TestIndexSpecialCharsAndCaseSensitiveListDir(t *testing.T) {
	idx, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer idx.Close()

	id := testBlobID(1)
	ev := &Event{
		DeviceID: "devA",
		Seq:      1,
		HLC:      HLC{WallMS: 1000, Logical: 1},
		Ops: []EventOp{
			{Kind: OpPut, Path: "100%_dir/a_b.txt", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}}},
			{Kind: OpPut, Path: "100X_dir/c.txt", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}}},
			{Kind: OpPut, Path: "Docs/file.txt", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}}},
			{Kind: OpPut, Path: "docs/other.txt", EntryKind: KindFile, Size: 10, ContentHash: id, ChunkAlgo: pack.ChunkAlgoFixed64MPack, Refs: []pack.BlobRef{{BlobID: id, Length: 10}}},
		},
	}
	if err := idx.ApplyEvent("evt_1", "meta-devA-00001", ev, ev.HLC); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}

	got, err := idx.Entries().ListDir("100%_dir")
	if err != nil || len(got) != 1 || got[0].Path != "100%_dir/a_b.txt" {
		t.Fatalf("ListDir with %% wildcard returned %+v err=%v", got, err)
	}
	docs, err := idx.Entries().ListDir("docs")
	if err != nil || len(docs) != 1 || docs[0].Path != "docs/other.txt" {
		t.Fatalf("case-sensitive ListDir returned %+v err=%v", docs, err)
	}
}

func TestSyncCommitAndCompactEndToEnd(t *testing.T) {
	ctx := context.Background()
	store, kr := newTestStoreAndVault(t)
	now := time.Unix(1700000000, 0)

	idxA, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("OpenIndex A: %v", err)
	}
	defer idxA.Close()
	mgrA := &Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idxA,
		StateDir: t.TempDir(),
		DeviceID: "devA",
		Now:      func() time.Time { return now },
	}

	id := testBlobID(7)
	_, _, err = mgrA.CommitBatch(ctx, []EventOp{{
		Kind:        OpPut,
		Path:        "notes/hello.txt",
		EntryKind:   KindFile,
		Size:        42,
		ContentHash: id,
		ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
		Refs:        []pack.BlobRef{{BlobID: id, Offset: 0, Length: 42}},
		InlineBlobs: []BlobRecord{{
			BlobID:     id,
			ReleaseTag: "vol-devA-00001",
			EncSize:    160,
			PlainSize:  42,
			Kind:       BlobPack,
			CreatedHLC: HLC{WallMS: now.UnixMilli()},
			DeviceID:   "devA",
		}},
	}})
	if err != nil {
		t.Fatalf("CommitBatch: %v", err)
	}
	if _, _, err := mgrA.Compact(ctx, HLC{}); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// Fresh Device B bootstraps from snapshot and sees notes/hello.txt + blob location.
	idxB, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("OpenIndex B: %v", err)
	}
	defer idxB.Close()
	mgrB := &Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idxB,
		StateDir: t.TempDir(),
		DeviceID: "devB",
		Now:      func() time.Time { return now.Add(time.Second) },
	}
	res, err := mgrB.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync B: %v", err)
	}
	if res.SnapshotsMerged != 1 {
		t.Fatalf("expected 1 snapshot merged, got %d", res.SnapshotsMerged)
	}
	e, ok, err := idxB.Entries().Get("notes/hello.txt")
	if err != nil || !ok || e.Size != 42 {
		t.Fatalf("Device B missing notes/hello.txt: ok=%v e=%+v err=%v", ok, e, err)
	}
	locs, err := idxB.Entries().GetBlobLocations(id)
	if err != nil || len(locs) != 1 || locs[0].ReleaseTag != "vol-devA-00001" {
		t.Fatalf("Device B blob locations mismatch: %+v err=%v", locs, err)
	}
	if referenced, _ := idxB.Entries().IsBlobReferenced(id); !referenced {
		t.Fatalf("expected entry_blob_refs to mark blob as referenced")
	}
}

func TestValidateLogicalPathRejections(t *testing.T) {
	bad := []string{"", "/abs", "trailing/", "a//b", "../esc", "a/../b", "a/./b", "a\\b", "a\x00b"}
	for _, p := range bad {
		if err := ValidateLogicalPath(p); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("expected ErrInvalidPath for %q, got %v", p, err)
		}
	}
	// Ensure unused import guard stays happy with bytes.
	_ = bytes.Equal
}
