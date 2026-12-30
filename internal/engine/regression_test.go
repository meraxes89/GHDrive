package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

type countingStore struct {
	storage.BlobStore
	getCalls   atomic.Int64
	rangeCalls atomic.Int64
	noRange    bool
	bad422Size int64
}

func (c *countingStore) Capabilities() storage.Capabilities {
	caps := c.BlobStore.Capabilities()
	if c.noRange {
		caps.SupportsRange = false
	}
	return caps
}

func (c *countingStore) Get(ctx context.Context, vol, name string) (io.ReadCloser, storage.AssetInfo, error) {
	c.getCalls.Add(1)
	return c.BlobStore.Get(ctx, vol, name)
}

func (c *countingStore) GetRange(ctx context.Context, vol, name string, start, end int64) (io.ReadCloser, storage.RangeInfo, error) {
	if c.noRange {
		return nil, storage.RangeInfo{}, storage.ErrRangeNotSupported
	}
	c.rangeCalls.Add(1)
	return c.BlobStore.GetRange(ctx, vol, name, start, end)
}

func (c *countingStore) Put(ctx context.Context, vol, name string, body io.ReadSeeker, opts storage.PutOptions) (storage.AssetInfo, error) {
	if c.bad422Size > 0 {
		return storage.AssetInfo{}, &storage.AlreadyExistsError{
			Existing: storage.AssetInfo{VolumeTag: vol, Name: name, Size: c.bad422Size},
		}
	}
	return c.BlobStore.Put(ctx, vol, name, body, opts)
}

func TestRegression_TransferQueueDirectionIsolation(t *testing.T) {
	idx, err := manifest.OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer idx.Close()

	if err := idx.Transfers().Upsert(manifest.TransferItem{
		Direction:   "upload",
		LocalPath:   "/src/same.bin",
		LogicalPath: "same.bin",
		State:       "uploading",
		Size:        100,
	}); err != nil {
		t.Fatalf("upsert upload: %v", err)
	}
	if err := idx.Transfers().Upsert(manifest.TransferItem{
		Direction:   "download",
		LocalPath:   "/dst/same.bin",
		LogicalPath: "same.bin",
		State:       "downloading",
		Size:        200,
	}); err != nil {
		t.Fatalf("upsert download: %v", err)
	}

	up, ok, err := idx.Transfers().Get("upload", "same.bin")
	if err != nil || !ok || up.Size != 100 {
		t.Fatalf("upload row clobbered: ok=%v size=%d err=%v", ok, up.Size, err)
	}
	dn, ok, err := idx.Transfers().Get("download", "same.bin")
	if err != nil || !ok || dn.Size != 200 {
		t.Fatalf("download row clobbered: ok=%v size=%d err=%v", ok, dn.Size, err)
	}
}

func TestRegression_OutboxPullBeforeFlush_S6Contract3(t *testing.T) {
	var cs *countingStore
	env := newTestEnv(t, "dev1", func(bs storage.BlobStore) storage.BlobStore {
		cs = &countingStore{BlobStore: bs}
		return cs
	})
	_ = cs

	src := filepath.Join(env.root, "src")
	writeTestFile(t, filepath.Join(src, "a.txt"), makePattern(1, 300))
	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: src}); err != nil {
		t.Fatalf("initial Push: %v", err)
	}

	// Find the live blob backing a.txt.
	ent, ok, err := env.idx.Entries().Get("a.txt")
	if err != nil || !ok || len(ent.Refs) == 0 {
		t.Fatalf("expected entry a.txt with ref")
	}
	blobID := ent.Refs[0].BlobID
	locs, _ := env.idx.Entries().GetBlobLocations(blobID)
	if len(locs) == 0 {
		t.Fatalf("expected blob location")
	}
	relTag := locs[0].ReleaseTag

	// Create a pending local outbox event referencing blobID (not uploaded yet).
	outboxDir := filepath.Join(env.stateDir, "outbox")
	_ = os.MkdirAll(outboxDir, 0o700)
	hlc := manifest.HLC{WallMS: time.Now().UnixMilli() + 1000, Logical: 1}
	ev := &manifest.Event{
		DeviceID: "dev1",
		Seq:      99,
		HLC:      hlc,
		Ops: []manifest.EventOp{{
			Kind:        manifest.OpPut,
			Path:        "copy_of_a.txt",
			EntryKind:   manifest.KindFile,
			Size:        ent.Size,
			ContentHash: ent.ContentHash,
			ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
			Refs:        ent.Refs,
		}},
	}
	plain, _ := manifest.EncodeEvent(ev)
	assetName, _ := manifest.EventAssetName(hlc, "dev1", 99)
	enc, _ := manifest.EncryptMetaBlob(env.kr, "meta", assetName, plain)
	encPath := filepath.Join(outboxDir, assetName)
	_ = os.WriteFile(encPath, enc, 0o600)
	if err := env.idx.Outbox().Record(manifest.OutboxRecord{
		Seq:        99,
		AssetName:  assetName,
		ReleaseTag: "meta-dev1-00001",
		HLC:        hlc,
		EncPath:    encPath,
		EncSize:    int64(len(enc)),
		State:      "pending",
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		t.Fatalf("RecordOutboxEvent: %v", err)
	}

	// Simulate Device B marking blobID as deleted remotely.
	dev2State := filepath.Join(env.root, "state-dev2")
	dev2Idx, err := manifest.OpenIndex(dev2State)
	if err != nil {
		t.Fatalf("dev2 OpenIndex: %v", err)
	}
	defer dev2Idx.Close()
	dev2Mgr := &manifest.Manager{
		Store:    env.store,
		Keyring:  env.kr,
		Index:    dev2Idx,
		StateDir: dev2State,
		DeviceID: "dev2",
	}
	if _, err := dev2Mgr.SyncPull(context.Background()); err != nil {
		t.Fatalf("dev2 SyncPull: %v", err)
	}
	if _, _, err := dev2Mgr.CommitBatch(context.Background(), []manifest.EventOp{{
		Kind:       manifest.OpBlobState,
		BlobID:     blobID,
		ReleaseTag: relTag,
		BlobState:  manifest.BlobGCDeleted,
	}}); err != nil {
		t.Fatalf("dev2 CommitBatch OpBlobState: %v", err)
	}

	// Without RecoverOutbox, Push MUST block with ErrOutboxBlobRetired.
	_, err = env.eng.Push(context.Background(), PushOptions{LocalRoot: src})
	if !errors.Is(err, ErrOutboxBlobRetired) {
		t.Fatalf("expected ErrOutboxBlobRetired, got %v", err)
	}

	// With RecoverOutbox, Push replaces seq 99 with OpNoop and succeeds.
	res, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot:     src,
		RecoverOutbox: true,
	})
	if err != nil {
		t.Fatalf("Push with RecoverOutbox failed: %v", err)
	}
	if len(res.Warnings) == 0 {
		t.Fatalf("expected warning about OpNoop replacement")
	}
	if _, exists, _ := env.idx.Entries().Get("copy_of_a.txt"); exists {
		t.Fatalf("blocked outbox op must NOT have created copy_of_a.txt")
	}
}

func TestRegression_DedupSkipsRetiringAndDeleted(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	blobID := [32]byte{0xDE, 0xAD}

	// Insert retiring location.
	ev := &manifest.Event{
		DeviceID: "dev1",
		Seq:      1,
		HLC:      manifest.HLC{WallMS: time.Now().UnixMilli(), Logical: 1},
		Ops: []manifest.EventOp{{
			Kind:       manifest.OpBlobState,
			BlobID:     blobID,
			ReleaseTag: "vol-dev1-00001",
			BlobState:  manifest.BlobGCRetiring,
		}},
	}
	if err := env.idx.ApplyEvent("evt_1", "meta-dev1-00001", ev, ev.HLC); err != nil {
		t.Fatalf("ApplyEvent: %v", err)
	}
	if _, ok, err := env.idx.Entries().LookupLiveBlobLocation(blobID); err != nil || ok {
		t.Fatalf("expected LookupLiveBlobLocation to skip retiring blob, got ok=%v err=%v", ok, err)
	}
}

func TestRegression_AlreadyExistsSizeMismatch(t *testing.T) {
	var cs *countingStore
	env := newTestEnv(t, "dev1", func(bs storage.BlobStore) storage.BlobStore {
		cs = &countingStore{BlobStore: bs, bad422Size: 999999}
		return cs
	})
	src := filepath.Join(env.root, "src")
	writeTestFile(t, filepath.Join(src, "solo.bin"), makePattern(5, 150*1024))

	res, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot: src,
		SyncFirst: BoolPtr(false),
	})
	if err != nil {
		t.Fatalf("Push returned fatal err: %v", err)
	}
	if len(res.Errors) == 0 || !errors.Is(res.Errors[0].Cause, ErrBlobSizeMismatch) {
		t.Fatalf("expected ErrBlobSizeMismatch, got errors=%+v", res.Errors)
	}
}

func TestRegression_DeleteRemoteSafetyBarriers(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	src := filepath.Join(env.root, "src")
	writeTestFile(t, filepath.Join(src, "keep.txt"), []byte("keep"))
	writeTestFile(t, filepath.Join(src, "gone.txt"), []byte("gone"))
	writeTestFile(t, filepath.Join(src, "excl.log"), []byte("log"))

	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: src}); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// 1. Empty root aborts DeleteRemote.
	empty := filepath.Join(env.root, "empty")
	_ = os.MkdirAll(empty, 0o755)
	if _, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot:    empty,
		DeleteRemote: true,
	}); !errors.Is(err, ErrDeleteAborted) {
		t.Fatalf("expected ErrDeleteAborted on empty root, got %v", err)
	}

	// 2. Remove gone.txt and excl.log locally, exclude *.log, verify MaxDelete=0? Use 2 deletions vs MaxDelete=1.
	_ = os.Remove(filepath.Join(src, "gone.txt"))
	_ = os.Remove(filepath.Join(src, "excl.log"))
	if _, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot:      src,
		DeleteRemote:   true,
		DeleteExcluded: true,
		MaxDelete:      1,
	}); !errors.Is(err, ErrDeleteAborted) {
		t.Fatalf("expected ErrDeleteAborted on MaxDelete, got %v", err)
	}

	// 3. Normal DeleteRemote with exclude rule deletes gone.txt but protects excl.log.
	res, err := env.eng.Push(context.Background(), PushOptions{
		LocalRoot:    src,
		DeleteRemote: true,
		Filters:      []FilterRule{{Include: false, Pattern: "*.log"}},
	})
	if err != nil {
		t.Fatalf("DeleteRemote Push: %v", err)
	}
	if res.FilesDeleted != 1 {
		t.Fatalf("expected FilesDeleted=1, got %d", res.FilesDeleted)
	}
	if ent, ok, _ := env.idx.Entries().Get("gone.txt"); ok && ent.Kind != manifest.KindTombstone {
		t.Fatalf("expected gone.txt tombstoned")
	}
	if ent, ok, _ := env.idx.Entries().Get("excl.log"); !ok || ent.Kind != manifest.KindFile {
		t.Fatalf("expected excl.log preserved when DeleteExcluded==false")
	}
}

func TestRegression_PullCaseCollisionAndSymlinkEscape(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	// Use two separate source directories so both case-colliding logical paths
	// are pushed even on case-insensitive filesystems (e.g. Windows NTFS).
	srcUpper := filepath.Join(env.root, "srcUpper")
	srcLower := filepath.Join(env.root, "srcLower")
	dst := filepath.Join(env.root, "dst")
	writeTestFile(t, filepath.Join(srcUpper, "README.md"), []byte("upper"))
	writeTestFile(t, filepath.Join(srcLower, "readme.md"), []byte("lower"))

	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: srcUpper}); err != nil {
		t.Fatalf("Push upper: %v", err)
	}
	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: srcLower}); err != nil {
		t.Fatalf("Push lower: %v", err)
	}
	if _, err := env.eng.Pull(context.Background(), PullOptions{LocalRoot: dst}); !errors.Is(err, ErrCaseCollision) {
		t.Fatalf("expected ErrCaseCollision, got %v", err)
	}

	// Symlink escape gate.
	env2 := newTestEnv(t, "dev2", nil)
	src2 := filepath.Join(env2.root, "src")
	dst2 := filepath.Join(env2.root, "dst")
	outside := filepath.Join(env2.root, "outside")
	_ = os.MkdirAll(outside, 0o755)
	_ = os.MkdirAll(dst2, 0o755)
	if err := os.Symlink(outside, filepath.Join(dst2, "escape")); err != nil {
		t.Skipf("symlinks unavailable on this platform: %v", err)
	}
	writeTestFile(t, filepath.Join(src2, "escape", "pwn.txt"), []byte("nope"))

	if _, err := env2.eng.Push(context.Background(), PushOptions{LocalRoot: src2}); err != nil {
		t.Fatalf("Push2: %v", err)
	}
	if _, err := env2.eng.Pull(context.Background(), PullOptions{LocalRoot: dst2}); !errors.Is(err, ErrSymlinkEscape) {
		t.Fatalf("expected ErrSymlinkEscape, got %v", err)
	}
}

func TestRegression_CoalescingPlanner_FrameAligned(t *testing.T) {
	var cs *countingStore
	env := newTestEnv(t, "dev1", func(bs storage.BlobStore) storage.BlobStore {
		cs = &countingStore{BlobStore: bs}
		return cs
	})
	src := filepath.Join(env.root, "src")
	for i := 0; i < 6; i++ {
		writeTestFile(t, filepath.Join(src, "f"+string(rune('0'+i))+".txt"), makePattern(byte(i+1), 200))
	}
	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: src}); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// Dense pull (6 files >= CoalesceMinEntries=4) => 1 Get, 0 GetRange.
	dstDense := filepath.Join(env.root, "dst-dense")
	cs.getCalls.Store(0)
	cs.rangeCalls.Store(0)
	if _, err := env.eng.Pull(context.Background(), PullOptions{LocalRoot: dstDense}); err != nil {
		t.Fatalf("dense Pull: %v", err)
	}
	if cs.getCalls.Load() != 1 || cs.rangeCalls.Load() != 0 {
		t.Fatalf("dense Pull expected 1 Get & 0 GetRange, got get=%d range=%d", cs.getCalls.Load(), cs.rangeCalls.Load())
	}

	// Test SupportsRange=false fallback.
	cs.noRange = true
	cs.getCalls.Store(0)
	cs.rangeCalls.Store(0)
	dstNoRange := filepath.Join(env.root, "dst-norange")
	if _, err := env.eng.Pull(context.Background(), PullOptions{
		LocalRoot:    dstNoRange,
		RemotePrefix: "f0.txt",
	}); err != nil {
		t.Fatalf("noRange Pull: %v", err)
	}
	if cs.getCalls.Load() != 1 || cs.rangeCalls.Load() != 0 {
		t.Fatalf("noRange Pull expected 1 Get & 0 GetRange, got get=%d range=%d", cs.getCalls.Load(), cs.rangeCalls.Load())
	}
}

func TestRegression_CorruptDownloadRejected(t *testing.T) {
	env := newTestEnv(t, "dev1", nil)
	src := filepath.Join(env.root, "src")
	dst := filepath.Join(env.root, "dst")
	writeTestFile(t, filepath.Join(src, "safe.txt"), makePattern(8, 2000))
	if _, err := env.eng.Push(context.Background(), PushOptions{LocalRoot: src}); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// Pre-populate good local file (different mtime so Pull attempts download).
	goodData := []byte("existing-good-content")
	writeTestFile(t, filepath.Join(dst, "safe.txt"), goodData)

	// Corrupt the encrypted data blob on disk.
	ent, _, _ := env.idx.Entries().Get("safe.txt")
	locs, _ := env.idx.Entries().GetBlobLocations(ent.Refs[0].BlobID)
	assetName := volume.FormatDataAssetName(ent.Refs[0].BlobID)
	blobPath := filepath.Join(env.storeDir, locs[0].ReleaseTag, assetName)
	raw, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF
	if err := os.WriteFile(blobPath, raw, 0o600); err != nil {
		t.Fatalf("corrupt blob: %v", err)
	}

	res, err := env.eng.Pull(context.Background(), PullOptions{LocalRoot: dst})
	if err != nil {
		t.Fatalf("Pull unexpected fatal err: %v", err)
	}
	if len(res.Errors) == 0 || !errors.Is(res.Errors[0].Cause, ErrCorruptData) {
		t.Fatalf("expected ErrCorruptData, got %+v", res.Errors)
	}
	after, _ := os.ReadFile(filepath.Join(dst, "safe.txt"))
	if string(after) != string(goodData) {
		t.Fatalf("corrupt download overwrote good destination file!")
	}
}
