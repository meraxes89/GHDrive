package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/zeebo/blake3"
)

func keyedSum(key [32]byte, data []byte) [32]byte {
	h, err := blake3.NewKeyed(key[:])
	if err != nil {
		panic(err)
	}
	_, _ = h.Write(data)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func TestChecker_OTGMtimeShiftHealAndSecondRunFastSkip(t *testing.T) {
	dir := t.TempDir()
	var key [32]byte
	key[0] = 7

	content := []byte("wedding-photo-data-0123456789")
	sum := keyedSum(key, content)
	remoteTime := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	p := filepath.Join(dir, "IMG_001.jpg")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate FAT32 +5h30m timezone shift between tablet and phone.
	shifted := remoteTime.Add(5*time.Hour + 30*time.Minute)
	if err := os.Chtimes(p, shifted, shifted); err != nil {
		t.Fatal(err)
	}

	items := []CheckItem{{
		LocalPath:   p,
		LogicalPath: "IMG_001.jpg",
		HasRemote:   true,
		Remote: manifest.FileEntry{
			Path:        "IMG_001.jpg",
			Kind:        manifest.KindFile,
			Size:        int64(len(content)),
			ModTimeNS:   remoteTime.UnixNano(),
			ContentHash: sum,
		},
	}}

	// Run 1: Tier 3 hash fallback skips transfer AND heals local mtime.
	out1 := CheckPool(context.Background(), items, CheckConfig{
		Direction:   CheckPull,
		Workers:     4,
		MtimeWindow: 2 * time.Second,
		Overwrite:   true,
		HashKey:     key,
	})
	if out1[0].Decision != DecisionSkipHash {
		t.Fatalf("run 1: expected DecisionSkipHash, got %v (err=%v)", out1[0].Decision, out1[0].Err)
	}
	if !out1[0].MtimeHealed {
		t.Fatal("run 1: expected MtimeHealed == true")
	}

	// Run 2: mtime now matches -> Tier 2 instant fast-skip with 0 bytes hashed.
	out2 := CheckPool(context.Background(), items, CheckConfig{
		Direction:   CheckPull,
		Workers:     4,
		MtimeWindow: 2 * time.Second,
		Overwrite:   true,
		HashKey:     key,
	})
	if out2[0].Decision != DecisionSkipFast || out2[0].BytesHashed != 0 {
		t.Fatalf("run 2: expected DecisionSkipFast with 0 bytes hashed, got %+v", out2[0])
	}
}

func TestChecker_DryRunNoOverwriteAndChtimesError(t *testing.T) {
	dir := t.TempDir()
	var key [32]byte
	key[1] = 3

	content := []byte("same-content-different-mtime")
	sum := keyedSum(key, content)
	remoteTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	drifted := remoteTime.Add(3 * time.Hour)

	p := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, drifted, drifted); err != nil {
		t.Fatal(err)
	}

	item := CheckItem{
		LocalPath:   p,
		LogicalPath: "photo.jpg",
		HasRemote:   true,
		Remote: manifest.FileEntry{
			Path:        "photo.jpg",
			Kind:        manifest.KindFile,
			Size:        int64(len(content)),
			ModTimeNS:   remoteTime.UnixNano(),
			ContentHash: sum,
		},
	}

	// DryRun must NOT call Chtimes or mutate disk mtime.
	called := false
	out := CheckPool(context.Background(), []CheckItem{item}, CheckConfig{
		Direction: CheckPull,
		DryRun:    true,
		Overwrite: true,
		HashKey:   key,
		Chtimes: func(string, time.Time, time.Time) error {
			called = true
			return nil
		},
	})
	if out[0].Decision != DecisionSkipHash || out[0].MtimeHealed || called {
		t.Fatalf("dry-run mutated mtime: out=%+v called=%v", out[0], called)
	}

	// Overwrite: false must NOT call Chtimes.
	out = CheckPool(context.Background(), []CheckItem{item}, CheckConfig{
		Direction: CheckPull,
		Overwrite: false,
		HashKey:   key,
		Chtimes: func(string, time.Time, time.Time) error {
			called = true
			return nil
		},
	})
	if out[0].Decision != DecisionSkipHash || out[0].MtimeHealed || called {
		t.Fatalf("no-overwrite mutated mtime: out=%+v called=%v", out[0], called)
	}

	// Push must NEVER call Chtimes.
	out = CheckPool(context.Background(), []CheckItem{item}, CheckConfig{
		Direction: CheckPush,
		Overwrite: true,
		HashKey:   key,
		Chtimes: func(string, time.Time, time.Time) error {
			called = true
			return nil
		},
	})
	if out[0].Decision != DecisionSkipHash || out[0].MtimeHealed || called {
		t.Fatalf("push mutated mtime: out=%+v called=%v", out[0], called)
	}

	// Failing Chtimes (EPERM on Android sdcardfs/FAT32) must still skip download.
	out = CheckPool(context.Background(), []CheckItem{item}, CheckConfig{
		Direction: CheckPull,
		Overwrite: true,
		HashKey:   key,
		Chtimes: func(string, time.Time, time.Time) error {
			return os.ErrPermission
		},
	})
	if out[0].Decision != DecisionSkipHash || out[0].MtimeHealed || out[0].Err != nil {
		t.Fatalf("chtimes EPERM should be non-fatal skip: %+v", out[0])
	}
}

func TestChecker_NoHashFallbackAndSymlinkGuard(t *testing.T) {
	dir := t.TempDir()
	var key [32]byte
	content := []byte("hello")
	sum := keyedSum(key, content)
	remoteTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, remoteTime.Add(time.Hour), remoteTime.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	out := CheckPool(context.Background(), []CheckItem{{
		LocalPath:   p,
		LogicalPath: "f.txt",
		HasRemote:   true,
		Remote: manifest.FileEntry{
			Path:        "f.txt",
			Kind:        manifest.KindFile,
			Size:        int64(len(content)),
			ModTimeNS:   remoteTime.UnixNano(),
			ContentHash: sum,
		},
	}}, CheckConfig{
		Direction:      CheckPull,
		Overwrite:      true,
		NoHashFallback: true,
		HashKey:        key,
	})
	if out[0].Decision != DecisionTransfer || out[0].BytesHashed != 0 {
		t.Fatalf("expected Transfer with 0 bytes hashed under NoHashFallback, got %+v", out[0])
	}

	// Symlink guard (skip on platforms without symlink permission).
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(p, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	sout := CheckPool(context.Background(), []CheckItem{{
		LocalPath:   link,
		LogicalPath: "link.txt",
		HasRemote:   true,
		Remote:      manifest.FileEntry{Path: "link.txt", Kind: manifest.KindFile, Size: int64(len(content))},
	}}, CheckConfig{Direction: CheckPull, Overwrite: true, HashKey: key})
	if sout[0].Decision != DecisionError || !errors.Is(sout[0].Err, ErrSymlinkEscape) {
		t.Fatalf("expected ErrSymlinkEscape, got %+v", sout[0])
	}
}

func TestChecker_DeterministicOrderAndCancelMidCheck(t *testing.T) {
	dir := t.TempDir()
	var key [32]byte
	const n = 40
	items := make([]CheckItem, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("f_%02d.bin", i)
		p := filepath.Join(dir, name)
		data := []byte(fmt.Sprintf("payload-%02d", i))
		if i%3 != 0 {
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		items[i] = CheckItem{
			LocalPath:   p,
			LogicalPath: name,
			HasRemote:   true,
			Remote: manifest.FileEntry{
				Path:        name,
				Kind:        manifest.KindFile,
				Size:        int64(len(data)),
				ModTimeNS:   time.Now().Add(-time.Hour).UnixNano(),
				ContentHash: keyedSum(key, data),
			},
		}
	}

	baseline := CheckPool(context.Background(), items, CheckConfig{
		Direction: CheckPush,
		Workers:   8,
		HashKey:   key,
	})
	for run := 0; run < 5; run++ {
		got := CheckPool(context.Background(), items, CheckConfig{
			Direction: CheckPush,
			Workers:   8,
			HashKey:   key,
		})
		for i := range items {
			if got[i].Decision != baseline[i].Decision {
				t.Fatalf("run %d idx %d nondeterministic: %v != %v", run, i, got[i].Decision, baseline[i].Decision)
			}
		}
	}

	// Cancel mid-hash of a large file must return quickly.
	big := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(big, bytes.Repeat([]byte{0x42}, 4*1024*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	cout := CheckPool(ctx, []CheckItem{{
		LocalPath:   big,
		LogicalPath: "big.bin",
		HasRemote:   true,
		Remote:      manifest.FileEntry{Path: "big.bin", Kind: manifest.KindFile, Size: 4 * 1024 * 1024},
	}}, CheckConfig{Direction: CheckPull, Overwrite: true, HashKey: key})
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("cancel took too long: %v", time.Since(start))
	}
	if cout[0].Decision != DecisionError {
		t.Fatalf("expected DecisionError on cancelled ctx, got %+v", cout[0])
	}
}

func TestProbeModifyWindow_AndQuantize(t *testing.T) {
	dir := t.TempDir()
	w, err := probeModifyWindow(dir)
	if err != nil {
		t.Fatalf("probeModifyWindow failed: %v", err)
	}
	if w != time.Nanosecond && w != 10*time.Millisecond && w != time.Second && w != 2*time.Second {
		t.Fatalf("unexpected quantized window: %v", w)
	}
	// Must leave zero probe files behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("probe left %d temp file(s) behind", len(entries))
	}
	if quantizeMtimeDiff(0) != time.Nanosecond ||
		quantizeMtimeDiff(5*time.Millisecond) != 10*time.Millisecond ||
		quantizeMtimeDiff(500*time.Millisecond) != time.Second ||
		quantizeMtimeDiff(1500*time.Millisecond) != 2*time.Second {
		t.Fatal("quantizeMtimeDiff mismatch")
	}
}

func TestRecoverPartChunks_CrossDeviceAndCorruption(t *testing.T) {
	dir := t.TempDir()
	var key [32]byte
	key[5] = 11

	c0 := bytes.Repeat([]byte("A"), 200*1024)
	c1 := bytes.Repeat([]byte("B"), 200*1024)
	c2 := bytes.Repeat([]byte("C"), 100*1024)
	h0, h1, h2 := keyedSum(key, c0), keyedSum(key, c1), keyedSum(key, c2)

	partPath := filepath.Join(dir, "video.mp4.ghdrive-part")
	// Write chunks 0 and 1, leave chunk 2 missing (zeros or truncated).
	var partial bytes.Buffer
	partial.Write(c0)
	partial.Write(c1)
	if err := os.WriteFile(partPath, partial.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	entry := manifest.FileEntry{
		Path: "video.mp4",
		Kind: manifest.KindFile,
		Size: int64(len(c0) + len(c1) + len(c2)),
		Refs: []pack.BlobRef{
			{BlobID: h0, Offset: 0, Length: int64(len(c0))},
			{BlobID: h1, Offset: 0, Length: int64(len(c1))},
			{BlobID: h2, Offset: 0, Length: int64(len(c2))},
		},
	}

	done, _, ok, err := recoverPartChunks(context.Background(), partPath, entry, key, nil)
	if err != nil || !ok {
		t.Fatalf("expected recovery ok, got ok=%v err=%v", ok, err)
	}
	if !done[0] || !done[1] || done[2] {
		t.Fatalf("expected chunks {0,1} recovered, got %+v", done)
	}

	// Corrupt 1 byte inside chunk 1 -> must recover only chunk 0.
	raw := partial.Bytes()
	raw[len(c0)+10] ^= 0xff
	if err := os.WriteFile(partPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	done2, _, ok2, err2 := recoverPartChunks(context.Background(), partPath, entry, key, nil)
	if err2 != nil || !ok2 {
		t.Fatalf("expected partial recovery ok, got ok=%v err=%v", ok2, err2)
	}
	if !done2[0] || done2[1] || done2[2] {
		t.Fatalf("expected only chunk {0} recovered after corruption, got %+v", done2)
	}
}
