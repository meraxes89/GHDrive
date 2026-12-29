//go:build live

package smoke

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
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

// TestGitHubLiveSmoke exercises GHDrive end-to-end against a real EMPTY
// dedicated GitHub repository. Fails closed unless all 4 env vars are set
// AND the target repo contains zero meta-* or vol-* volumes.
func TestGitHubLiveSmoke(t *testing.T) {
	repo := os.Getenv("GHDRIVE_LIVE_REPO")
	token := os.Getenv("GHDRIVE_LIVE_TOKEN")
	key := os.Getenv("GHDRIVE_LIVE_KEY")
	confirm := os.Getenv("GHDRIVE_LIVE_CONFIRM_DESTRUCTIVE")
	if repo == "" || token == "" || key == "" || confirm != "1" {
		t.Skip("skipping live smoke test: require GHDRIVE_LIVE_REPO, GHDRIVE_LIVE_TOKEN, GHDRIVE_LIVE_KEY, and GHDRIVE_LIVE_CONFIRM_DESTRUCTIVE=1")
	}

	root := t.TempDir()
	cfg, err := config.Load(config.LoadOptions{
		Repo:     repo,
		Token:    token,
		Key:      key,
		StateDir: filepath.Join(root, "state"),
		CacheDir: filepath.Join(root, "cache"),
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	store, err := storage.NewGitHubReleaseStore(cfg, storage.GitHubOptions{})
	if err != nil {
		t.Fatalf("NewGitHubReleaseStore: %v", err)
	}
	defer store.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	if err := store.VerifyAccess(ctx); err != nil {
		t.Fatalf("VerifyAccess: %v", err)
	}

	// Fail closed: refuse any repo containing meta-* or vol-* volumes.
	existing, err := store.ListVolumes(ctx, "")
	if err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}
	for _, v := range existing {
		if strings.HasPrefix(v.Tag, "meta-") || strings.HasPrefix(v.Tag, "vol-") {
			t.Fatalf("refusing live smoke test: repo %s already has GHDrive volume %q", repo, v.Tag)
		}
	}

	// Detached cleanup ensures releases are removed even on test timeout/panic.
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanCancel()
		vols, err := store.ListVolumes(cleanCtx, "")
		if err != nil {
			t.Logf("cleanup ListVolumes error: %v", err)
			return
		}
		for _, v := range vols {
			if !strings.HasPrefix(v.Tag, "meta-") && !strings.HasPrefix(v.Tag, "vol-") {
				continue
			}
			assets, _ := store.List(cleanCtx, v.Tag)
			for _, a := range assets {
				_ = store.Delete(cleanCtx, v.Tag, a.Name)
			}
			if err := store.DeleteVolume(cleanCtx, v.Tag); err != nil {
				t.Logf("cleanup DeleteVolume(%s): %v", v.Tag, err)
			}
		}
	})

	params, err := crypto.DefaultKDFParams()
	if err != nil {
		t.Fatalf("DefaultKDFParams: %v", err)
	}
	_, kr, err := manifest.InitVault(ctx, store, []byte(key), params)
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	defer kr.Close()

	idx, err := manifest.OpenIndex(cfg.RepoStateDir())
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	defer idx.Close()

	mgr := &manifest.Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idx,
		StateDir: cfg.RepoStateDir(),
		DeviceID: cfg.DeviceID,
	}
	alloc, err := volume.NewAllocator(store, volume.AllocatorConfig{DeviceID: cfg.DeviceID})
	if err != nil {
		t.Fatalf("NewAllocator: %v", err)
	}
	if err := alloc.Init(ctx); err != nil {
		t.Fatalf("alloc.Init: %v", err)
	}

	po := pack.DefaultOptions()
	po.TempDir = cfg.RepoCacheDir()
	eng, err := engine.NewEngine(engine.EngineDeps{
		Config:   &cfg,
		Keyring:  kr,
		Store:    store,
		Manifest: mgr,
		Alloc:    alloc,
		PackOpts: po,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	_ = os.MkdirAll(src, 0o755)
	want := []byte("ghdrive live smoke test payload\n")
	if err := os.WriteFile(filepath.Join(src, "smoke.txt"), want, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Push(ctx, engine.PushOptions{LocalRoot: src}); err != nil {
		t.Fatalf("live Push: %v", err)
	}
	if _, err := eng.Pull(ctx, engine.PullOptions{LocalRoot: dst}); err != nil {
		t.Fatalf("live Pull: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "smoke.txt"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("live roundtrip mismatch: got=%q err=%v", got, err)
	}

	audit, err := volume.RunAudit(ctx, mgr, volume.AuditOptions{Deep: true})
	if err != nil {
		t.Fatalf("live fsck --deep: %v", err)
	}
	if audit.HasCritical() {
		t.Fatalf("live fsck found critical issues: %+v", audit.Findings)
	}
}
