package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

type testEnv struct {
	t        *testing.T
	root     string
	stateDir string
	cacheDir string
	storeDir string
	cfg      *config.Config
	kr       *crypto.Keyring
	store    *storage.LocalFSStore
	idx      *manifest.Index
	mgr      *manifest.Manager
	alloc    *volume.Allocator
	packOpts pack.Options
	eng      *Engine
}

func newTestEnv(t *testing.T, devID string, wrapStore func(storage.BlobStore) storage.BlobStore) *testEnv {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state-"+devID)
	cacheDir := filepath.Join(root, "cache-"+devID)
	storeDir := filepath.Join(root, "store")

	store, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var salt [32]byte
	salt[0] = 0x42
	master := [32]byte{1, 2, 3, 4, 5, 6, 7, 8}
	kr, err := crypto.NewKeyring(1, master, salt[:])
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	idx, err := manifest.OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	var bs storage.BlobStore = store
	if wrapStore != nil {
		bs = wrapStore(store)
	}

	mgr := &manifest.Manager{
		Store:    bs,
		Keyring:  kr,
		Index:    idx,
		StateDir: stateDir,
		DeviceID: devID,
	}

	alloc, err := volume.NewAllocator(bs, volume.AllocatorConfig{DeviceID: devID})
	if err != nil {
		t.Fatalf("NewAllocator: %v", err)
	}
	if err := alloc.Init(context.Background()); err != nil {
		t.Fatalf("alloc.Init: %v", err)
	}

	cfg := &config.Config{
		DeviceID: devID,
		StateDir: stateDir,
		CacheDir: cacheDir,
	}

	// Scaled pack options so tests cover all 4 lanes rapidly.
	po := pack.Options{
		ChunkSize:           256 * 1024,
		PackSize:            256 * 1024,
		StandaloneThreshold: 128 * 1024,
		FrameSize:           64 * 1024,
		AlignMinEntry:       32 * 1024,
		AlignGapLimit:       8 * 1024,
		MaxPackEntries:      256,
		MemorySpillBytes:    128 * 1024,
		TempDir:             cacheDir,
	}

	eng, err := NewEngine(EngineDeps{
		Config:   cfg,
		Keyring:  kr,
		Store:    bs,
		Manifest: mgr,
		Alloc:    alloc,
		PackOpts: po,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	return &testEnv{
		t:        t,
		root:     root,
		stateDir: stateDir,
		cacheDir: cacheDir,
		storeDir: storeDir,
		cfg:      cfg,
		kr:       kr,
		store:    store,
		idx:      idx,
		mgr:      mgr,
		alloc:    alloc,
		packOpts: po,
		eng:      eng,
	}
}

func makePattern(seed byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((int(seed)*31 + i*17) & 0xFF)
	}
	return b
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestPushPullRoundTrip_AllLanes(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	src := filepath.Join(env.root, "src")
	dst := filepath.Join(env.root, "dst")

	files := map[string][]byte{
		"empty.txt":            {},
		"docs/small1.txt":      makePattern(1, 500),
		"docs/small2.txt":      makePattern(2, 2000),
		"docs/unicode-café.md": []byte("hello café 世界"),
		"standalone.bin":       makePattern(3, 150*1024), // 128-256 KiB -> standalone
		"big/chunked.bin":      makePattern(4, 600*1024), // >=256 KiB -> 3 chunks
	}
	for rel, data := range files {
		writeTestFile(t, filepath.Join(src, filepath.FromSlash(rel)), data)
	}

	ctx := context.Background()
	pushRes, err := env.eng.Push(ctx, PushOptions{LocalRoot: src})
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if len(pushRes.Errors) > 0 {
		t.Fatalf("Push errors: %+v", pushRes.Errors)
	}
	if pushRes.FilesDone != len(files) {
		t.Fatalf("Push FilesDone=%d want=%d", pushRes.FilesDone, len(files))
	}

	// Second Push should skip everything cleanly.
	push2, err := env.eng.Push(ctx, PushOptions{LocalRoot: src})
	if err != nil {
		t.Fatalf("Push2: %v", err)
	}
	if push2.FilesSkipped != len(files) || push2.FilesPlanned != 0 {
		t.Fatalf("Push2 expected skip all: skipped=%d planned=%d", push2.FilesSkipped, push2.FilesPlanned)
	}

	pullRes, err := env.eng.Pull(ctx, PullOptions{LocalRoot: dst})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(pullRes.Errors) > 0 {
		t.Fatalf("Pull errors: %+v", pullRes.Errors)
	}
	if pullRes.FilesDone != len(files) {
		t.Fatalf("Pull FilesDone=%d want=%d", pullRes.FilesDone, len(files))
	}

	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read pulled %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("content mismatch for %s: got %d bytes want %d", rel, len(got), len(want))
		}
	}

	// Second Pull should skip all.
	pull2, err := env.eng.Pull(ctx, PullOptions{LocalRoot: dst})
	if err != nil {
		t.Fatalf("Pull2: %v", err)
	}
	if pull2.FilesSkipped != len(files) || pull2.FilesPlanned != 0 {
		t.Fatalf("Pull2 expected skip all: skipped=%d planned=%d", pull2.FilesSkipped, pull2.FilesPlanned)
	}
}

func TestDryRun_NoSideEffects(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	src := filepath.Join(env.root, "src")
	dst := filepath.Join(env.root, "dst")
	writeTestFile(t, filepath.Join(src, "a.txt"), []byte("hello"))

	res, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot: src,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("DryRun Push: %v", err)
	}
	if res.FilesPlanned != 1 || res.BlobsUploaded != 0 {
		t.Fatalf("unexpected dry-run push result: %+v", res)
	}
	if pending, _ := env.idx.Outbox().HasPending(); pending {
		t.Fatalf("DryRun Push wrote outbox event")
	}

	// Now real push, then dry-run pull.
	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: src}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	pres, err := env.eng.Pull(context.Background(), PullOptions{
		LocalRoot: dst,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("DryRun Pull: %v", err)
	}
	if pres.FilesPlanned != 1 {
		t.Fatalf("unexpected dry-run pull planned=%d", pres.FilesPlanned)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("DryRun Pull should not create dst dir")
	}
}

func TestFilters_IncludeExclude(t *testing.T) {
	f := NewFilter([]FilterRule{
		{Include: true, Pattern: "keep/**"},
		{Include: false, Pattern: "*.tmp"},
		{Include: true, Pattern: "**/*.md"},
	})
	if !f.Match("keep/file.tmp") {
		t.Fatalf("expected first matching rule (include keep/**) to win")
	}
	if f.Match("other/file.tmp") {
		t.Fatalf("expected *.tmp to be excluded")
	}
	if !f.Match("docs/readme.md") {
		t.Fatalf("expected **/*.md to be included")
	}
	// Only includes => unmatched excluded.
	onlyInc := NewFilter([]FilterRule{{Include: true, Pattern: "*.go"}})
	if onlyInc.Match("notes.txt") {
		t.Fatalf("expected unmatched path excluded when only include rules exist")
	}
	if !onlyInc.Match("main.go") {
		t.Fatalf("expected *.go included")
	}
}

func TestStreamFile_MatchesContent(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	src := filepath.Join(env.root, "src")
	wantEmpty := []byte{}
	wantSmall := makePattern(9, 1024)
	wantBig := makePattern(11, 600*1024)

	writeTestFile(t, filepath.Join(src, "e.bin"), wantEmpty)
	writeTestFile(t, filepath.Join(src, "s.bin"), wantSmall)
	writeTestFile(t, filepath.Join(src, "b.bin"), wantBig)

	if _, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot:       src,
		CreateEmptyDirs: true,
	}); err != nil {
		t.Fatalf("Push: %v", err)
	}

	for name, want := range map[string][]byte{"e.bin": wantEmpty, "s.bin": wantSmall, "b.bin": wantBig} {
		var buf bytes.Buffer
		n, err := env.eng.StreamFile(context.Background(), name, &buf)
		if err != nil {
			t.Fatalf("StreamFile %s: %v", name, err)
		}
		if n != int64(len(want)) || !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("StreamFile %s mismatch: n=%d want=%d", name, n, len(want))
		}
	}

	// Non-file should return ErrNotAFile.
	if err := env.idx.ApplyEvent("evt_dir", "meta-dev1-00001", &manifest.Event{
		DeviceID: "dev1",
		Seq:      999,
		HLC:      manifest.HLC{WallMS: time.Now().UnixMilli(), Logical: 1},
		Ops:      []manifest.EventOp{{Kind: manifest.OpPut, Path: "mydir", EntryKind: manifest.KindDir}},
	}, manifest.HLC{WallMS: time.Now().UnixMilli(), Logical: 1}); err != nil {
		t.Fatalf("ApplyEvent dir: %v", err)
	}
	var sink bytes.Buffer
	if _, err := env.eng.StreamFile(context.Background(), "mydir", &sink); !errors.Is(err, ErrNotAFile) {
		t.Fatalf("expected ErrNotAFile for dir, got %v", err)
	}
}

func TestTempBuffer_SpillAndCleanup(t *testing.T) {
	base := t.TempDir()
	live, err := NewRunTempDir(base, 1024*1024)
	if err != nil {
		t.Fatalf("NewRunTempDir live: %v", err)
	}
	defer live.Close()

	tb := NewTempBuffer(live, 64)
	defer tb.Close()
	payload := makePattern(7, 512)
	if _, err := tb.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !tb.Spilled() {
		t.Fatalf("expected TempBuffer to spill above ramLimit=64")
	}
	rs, err := tb.Reader()
	if err != nil {
		t.Fatalf("Reader: %v", err)
	}
	var got bytes.Buffer
	_, _ = got.ReadFrom(rs)
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("spilled data mismatch")
	}

	// Create stale unlocked sibling dir and verify CleanupTemp removes only stale unlocked.
	stale := filepath.Join(base, "run-99999-dead")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatalf("mkdir stale: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stale, old, old)
	_ = os.Chtimes(live.Path, old, old)

	removed := CleanupTemp(base, time.Hour)
	if removed != 1 {
		t.Fatalf("CleanupTemp removed=%d want=1", removed)
	}
	if _, err := os.Stat(live.Path); err != nil {
		t.Fatalf("live locked dir should NOT have been removed: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale unlocked dir should have been removed")
	}
}

func TestChunkCheckpoint_CodecAndS5Protection(t *testing.T) {
	id0 := [32]byte{0xAA, 0x01}
	id1 := [32]byte{0xBB, 0x02}
	cp := ChunkCheckpoint{
		ContentHash: [32]byte{0xCC},
		TotalSize:   512,
		ChunkSize:   256,
		Chunks: []ChunkRecord{
			{Index: 0, BlobID: id0, Offset: 0, PlainLen: 256, EncLen: 300, State: ChunkStateUploaded, ReleaseTag: "vol-dev1-00001", UploadedAt: 12345},
			{Index: 1, BlobID: id1, Offset: 256, PlainLen: 256, EncLen: 300, State: ChunkStateDeduped, ReleaseTag: "vol-dev2-00001", UploadedAt: 67890},
		},
	}
	raw, err := EncodeCheckpoint(cp)
	if err != nil {
		t.Fatalf("EncodeCheckpoint: %v", err)
	}
	got, err := DecodeCheckpoint(raw)
	if err != nil {
		t.Fatalf("DecodeCheckpoint: %v", err)
	}
	if len(got.Chunks) != 2 || got.Chunks[0].BlobID != id0 || got.Chunks[1].ReleaseTag != "vol-dev2-00001" || got.Chunks[1].UploadedAt != 67890 {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}

	// Verify S5 ProtectedBlobIDs() extracts both chunk BlobIDs from GHC1!
	idx, err := manifest.OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer idx.Close()
	if err := idx.Transfers().Upsert(manifest.TransferItem{
		Direction:      "upload",
		LocalPath:      "/tmp/big.bin",
		LogicalPath:    "big.bin",
		State:          "uploading",
		Size:           512,
		DoneChunksBlob: raw,
	}); err != nil {
		t.Fatalf("UpsertTransferItem: %v", err)
	}
	prot, err := idx.Entries().ProtectedBlobIDs()
	if err != nil {
		t.Fatalf("ProtectedBlobIDs: %v", err)
	}
	if _, ok := prot[id0]; !ok {
		t.Fatalf("expected id0 protected in ProtectedBlobIDs")
	}
	if _, ok := prot[id1]; !ok {
		t.Fatalf("expected id1 protected in ProtectedBlobIDs")
	}
}
