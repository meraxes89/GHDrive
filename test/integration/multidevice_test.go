package integration

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

type device struct {
	id       string
	stateDir string
	cacheDir string
	kr       *crypto.Keyring
	idx      *manifest.Index
	mgr      *manifest.Manager
	alloc    *volume.Allocator
	eng      *engine.Engine
}

func newDevice(t *testing.T, id string, root string, store storage.BlobStore, kr *crypto.Keyring) *device {
	t.Helper()
	stateDir := filepath.Join(root, "state-"+id)
	cacheDir := filepath.Join(root, "cache-"+id)

	idx, err := manifest.OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("OpenIndex(%s): %v", id, err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	mgr := &manifest.Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idx,
		StateDir: stateDir,
		DeviceID: id,
	}
	alloc, err := volume.NewAllocator(store, volume.AllocatorConfig{DeviceID: id})
	if err != nil {
		t.Fatalf("NewAllocator(%s): %v", id, err)
	}
	if err := alloc.Init(context.Background()); err != nil {
		t.Fatalf("alloc.Init(%s): %v", id, err)
	}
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
	cfg := &config.Config{
		DeviceID: id,
		StateDir: stateDir,
		CacheDir: cacheDir,
	}
	eng, err := engine.NewEngine(engine.EngineDeps{
		Config:   cfg,
		Keyring:  kr,
		Store:    store,
		Manifest: mgr,
		Alloc:    alloc,
		PackOpts: po,
	})
	if err != nil {
		t.Fatalf("NewEngine(%s): %v", id, err)
	}
	return &device{
		id:       id,
		stateDir: stateDir,
		cacheDir: cacheDir,
		kr:       kr,
		idx:      idx,
		mgr:      mgr,
		alloc:    alloc,
		eng:      eng,
	}
}

func TestMultiDevice_ConcurrentSyncCompactGC(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	storeDir := filepath.Join(root, "remote")

	store, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	defer store.Close()

	params, err := crypto.DefaultKDFParams()
	if err != nil {
		t.Fatalf("DefaultKDFParams: %v", err)
	}
	_, kr, err := manifest.InitVault(ctx, store, []byte("integration-passphrase"), params)
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	defer kr.Close()

	devA := newDevice(t, "dev-a", root, store, kr)
	devB := newDevice(t, "dev-b", root, store, kr)

	// 1. devA pushes initial mixed files.
	srcA := filepath.Join(root, "srcA")
	_ = os.MkdirAll(srcA, 0o755)
	_ = os.WriteFile(filepath.Join(srcA, "shared.txt"), []byte("v1-from-A"), 0o644)
	_ = os.WriteFile(filepath.Join(srcA, "empty.bin"), nil, 0o644)
	big := bytes.Repeat([]byte("chunkdata!"), 30000) // ~300 KiB -> chunked
	_ = os.WriteFile(filepath.Join(srcA, "big.bin"), big, 0o644)

	if _, err := devA.eng.Push(ctx, engine.PushOptions{LocalRoot: srcA}); err != nil {
		t.Fatalf("devA initial Push: %v", err)
	}

	// 2. devB syncs and pulls, verifies exact bytes.
	dstB := filepath.Join(root, "dstB")
	if _, err := devB.eng.Pull(ctx, engine.PullOptions{LocalRoot: dstB}); err != nil {
		t.Fatalf("devB Pull: %v", err)
	}
	gotBig, err := os.ReadFile(filepath.Join(dstB, "big.bin"))
	if err != nil || !bytes.Equal(gotBig, big) {
		t.Fatalf("devB big.bin mismatch: err=%v len=%d want=%d", err, len(gotBig), len(big))
	}

	// 3. Concurrent divergent writes on devA and devB.
	_ = os.WriteFile(filepath.Join(srcA, "onlyA.txt"), []byte("hello from A"), 0o644)
	srcB := filepath.Join(root, "srcB")
	_ = os.MkdirAll(srcB, 0o755)
	_ = os.WriteFile(filepath.Join(srcB, "onlyB.txt"), []byte("hello from B"), 0o644)

	if _, err := devA.eng.Push(ctx, engine.PushOptions{LocalRoot: srcA}); err != nil {
		t.Fatalf("devA Push onlyA: %v", err)
	}
	if _, err := devB.eng.Push(ctx, engine.PushOptions{LocalRoot: srcB}); err != nil {
		t.Fatalf("devB Push onlyB: %v", err)
	}

	// 4. Both sync and converge on the exact same live set.
	if _, err := devA.mgr.Sync(ctx); err != nil {
		t.Fatalf("devA Sync: %v", err)
	}
	if _, err := devB.mgr.Sync(ctx); err != nil {
		t.Fatalf("devB Sync: %v", err)
	}
	for _, d := range []*device{devA, devB} {
		for _, want := range []string{"shared.txt", "empty.bin", "big.bin", "onlyA.txt", "onlyB.txt"} {
			if ent, ok, err := d.idx.Entries().Get(want); err != nil || !ok || ent.Kind != manifest.KindFile {
				t.Fatalf("device %s missing converged entry %s (ok=%v err=%v)", d.id, want, ok, err)
			}
		}
	}

	// 5. Compact + deep fsck + dry-run GC.
	if _, _, err := devA.mgr.Compact(ctx, manifest.HLC{}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	audit, err := volume.RunAudit(ctx, devA.mgr, volume.AuditOptions{Deep: true})
	if err != nil {
		t.Fatalf("RunAudit(deep): %v", err)
	}
	if audit.HasCritical() {
		t.Fatalf("expected clean deep audit, got findings: %+v", audit.Findings)
	}
	plan, err := volume.RunGC(ctx, devA.mgr, volume.GCOptions{
		Execute: false,
		Now:     time.Now,
	})
	if err != nil {
		t.Fatalf("RunGC dry-run: %v", err)
	}
	if plan.Deleted != 0 || plan.Retired != 0 {
		t.Fatalf("dry-run GC mutated state: %+v", plan)
	}
}
