package manifest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/pack"
)

func TestComputeDU_PrefixDedupAndTombstones(t *testing.T) {
	ctx := context.Background()
	store, kr := newTestStoreAndVault(t)
	idx, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	mgr := &Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idx,
		StateDir: t.TempDir(),
		DeviceID: "dev1",
		Now:      func() time.Time { return time.Unix(1700000000, 0) },
	}

	sharedID := testBlobID(0x11)
	otherID := testBlobID(0x22)
	if _, _, err := mgr.CommitBatch(ctx, []EventOp{
		{
			Kind:        OpPut,
			Path:        "photos/a.jpg",
			EntryKind:   KindFile,
			Size:        100,
			ContentHash: sharedID,
			ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
			Refs:        []pack.BlobRef{{BlobID: sharedID, Offset: 0, Length: 100}},
			InlineBlobs: []BlobRecord{{BlobID: sharedID, ReleaseTag: "vol-1", EncSize: 5000, PlainSize: 4000, Kind: BlobPack}},
		},
		{
			Kind:        OpPut,
			Path:        "photos/b.jpg", // duplicate ref inside same shared pack
			EntryKind:   KindFile,
			Size:        100,
			ContentHash: sharedID,
			ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
			Refs:        []pack.BlobRef{{BlobID: sharedID, Offset: 0, Length: 100}},
		},
		{
			Kind:        OpPut,
			Path:        "photos2/c.jpg", // must NOT match prefix "photos"
			EntryKind:   KindFile,
			Size:        50,
			ContentHash: otherID,
			ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
			Refs:        []pack.BlobRef{{BlobID: otherID, Offset: 0, Length: 50}},
		},
		{
			Kind:      OpDelete,
			Path:      "photos/deleted.jpg",
			EntryKind: KindTombstone,
		},
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := idx.ComputeDU(ctx, DUOptions{Prefix: "photos", Depth: 1, TopN: 5})
	if err != nil {
		t.Fatalf("ComputeDU failed: %v", err)
	}
	if rep.FileCount != 2 || rep.LogicalBytes != 200 {
		t.Fatalf("expected 2 files / 200 bytes under photos, got files=%d bytes=%d", rep.FileCount, rep.LogicalBytes)
	}
	if rep.UniqueSlicePlainBytes != 100 || rep.DedupSavedBytes != 100 {
		t.Fatalf("expected slice dedup 100/100 (non-negative even on shared 5000B pack), got unique=%d saved=%d", rep.UniqueSlicePlainBytes, rep.DedupSavedBytes)
	}

	if _, err := idx.ComputeDU(ctx, DUOptions{Prefix: "nonexistent"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
