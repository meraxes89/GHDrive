package engine

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/zeebo/blake3"
)

func TestCheckDiffExactBytesTotalAndFastCountMode(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	idx, err := manifest.OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer idx.Close()

	var key [32]byte
	key[0] = 7

	// 1 size-mismatched 2 MiB file (must NOT be counted in BytesTotal).
	mismatchData := make([]byte, 2*1024*1024)
	if err := os.WriteFile(filepath.Join(dir, "mismatch.bin"), mismatchData, 0o600); err != nil {
		t.Fatal(err)
	}
	// 1 size-matched 1 MiB file (MUST be counted in BytesTotal).
	matchData := make([]byte, 1*1024*1024)
	matchData[0] = 42
	if err := os.WriteFile(filepath.Join(dir, "match.bin"), matchData, 0o600); err != nil {
		t.Fatal(err)
	}
	h, _ := blake3.NewKeyed(key[:])
	_, _ = h.Write(matchData)
	var matchSum [32]byte
	h.Sum(matchSum[:0])

	now := time.Now()
	ev := &manifest.Event{
		DeviceID: "dev01",
		Seq:      1,
		HLC:      manifest.HLC{WallMS: now.UnixMilli(), Logical: 1},
		Ops: []manifest.EventOp{
			{
				Kind:        manifest.OpPut,
				Path:        "mismatch.bin",
				EntryKind:   manifest.KindFile,
				Size:        1024, // differs from 2 MiB local file
				Mode:        0o644,
				ModTimeNS:   now.UnixNano(),
				ContentHash: matchSum,
				Refs:        []pack.BlobRef{{BlobID: matchSum, Offset: 0, Length: 1024}},
			},
			{
				Kind:        manifest.OpPut,
				Path:        "match.bin",
				EntryKind:   manifest.KindFile,
				Size:        int64(len(matchData)),
				Mode:        0o644,
				ModTimeNS:   now.UnixNano(),
				ContentHash: matchSum,
				Refs:        []pack.BlobRef{{BlobID: matchSum, Offset: 0, Length: int64(len(matchData))}},
			},
		},
	}
	if err := idx.ApplyEvent("ev1", "meta-dev01-00001", ev, ev.HLC); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var maxBytesTotal int64
	var sawCheck bool
	rep, err := CheckDiff(context.Background(), idx, CheckDiffOptions{
		LocalRoot: dir,
		Mode:      CheckModeHash,
		HashKey:   key,
		Checkers:  2,
		OnProgress: func(ev ProgressEvent) {
			if ev.Phase != "check" {
				return
			}
			mu.Lock()
			sawCheck = true
			if ev.BytesTotal > maxBytesTotal {
				maxBytesTotal = ev.BytesTotal
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("CheckDiff hash: %v", err)
	}
	if !sawCheck || maxBytesTotal != int64(len(matchData)) {
		t.Fatalf("expected BytesTotal==%d (excluding mismatched file), got %d (sawCheck=%v)", len(matchData), maxBytesTotal, sawCheck)
	}
	if len(rep.Match) != 1 || len(rep.Differ) != 1 {
		t.Fatalf("unexpected hash report: match=%v differ=%v", rep.Match, rep.Differ)
	}

	// Fast mode must keep BytesTotal == 0 (count mode).
	var fastBytesTotal int64
	_, err = CheckDiff(context.Background(), idx, CheckDiffOptions{
		LocalRoot: dir,
		Mode:      CheckModeFast,
		Checkers:  2,
		OnProgress: func(ev ProgressEvent) {
			if ev.Phase == "check" && ev.BytesTotal > fastBytesTotal {
				fastBytesTotal = ev.BytesTotal
			}
		},
	})
	if err != nil {
		t.Fatalf("CheckDiff fast: %v", err)
	}
	if fastBytesTotal != 0 {
		t.Fatalf("expected fast mode BytesTotal==0, got %d", fastBytesTotal)
	}
}
