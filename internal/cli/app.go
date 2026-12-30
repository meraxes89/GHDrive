package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

type appProfile struct {
	NeedRemote bool
	NeedKey    bool
	InitVault  bool // True only for `ghdrive init` (skips OpenVault & allows confirming passphrase)
	ReadOnlyDB bool
}

// App bundles initialized S1–S7 runtime components with deterministic Close().
type App struct {
	Config   config.Config
	Store    storage.BlobStore
	Keyring  *crypto.Keyring
	Vault    manifest.VaultHeader
	Index    *manifest.Index
	Manifest *manifest.Manager
	Alloc    *volume.Allocator
	Engine   *engine.Engine
	StateDir string
	CacheDir string
}

// Close deterministically zeroes keys, closes SQLite, and closes the BlobStore.
func (a *App) Close() {
	if a == nil {
		return
	}
	if a.Keyring != nil {
		a.Keyring.Close()
		a.Keyring = nil
	}
	if a.Index != nil {
		_ = a.Index.Close()
		a.Index = nil
	}
	if a.Store != nil {
		_ = a.Store.Close()
		a.Store = nil
	}
}

// SyncGuarded runs S7's pull-before-outbox-flush protocol across all mutating commands.
func (a *App) SyncGuarded(ctx context.Context, recoverOutbox bool) (manifest.SyncResult, error) {
	return a.SyncGuardedWithOptions(ctx, recoverOutbox, manifest.SyncOptions{})
}

func (a *App) SyncGuardedWithOptions(ctx context.Context, recoverOutbox bool, opts manifest.SyncOptions) (manifest.SyncResult, error) {
	sr, err := a.Manifest.SyncPullWithOptions(ctx, opts)
	if err != nil {
		return sr, err
	}
	pending, err := a.Index.Outbox().List()
	if err != nil {
		return sr, err
	}
	for _, rec := range pending {
		enc, rerr := os.ReadFile(rec.EncPath)
		if rerr != nil {
			return sr, fmt.Errorf("%w: read outbox %s: %v", engine.ErrOutboxBlobRetired, rec.AssetName, rerr)
		}
		plain, derr := manifest.DecryptMetaBlob(a.Keyring, "meta", rec.AssetName, enc, manifest.MaxEventPlainBytes)
		if derr != nil {
			return sr, fmt.Errorf("%w: decrypt outbox %s: %v", engine.ErrOutboxBlobRetired, rec.AssetName, derr)
		}
		ev, derr := manifest.DecodeEvent(plain)
		if derr != nil {
			return sr, fmt.Errorf("%w: decode outbox %s: %v", engine.ErrOutboxBlobRetired, rec.AssetName, derr)
		}
		for _, op := range ev.Ops {
			if op.Kind != manifest.OpPut && op.Kind != manifest.OpMove {
				continue
			}
			for _, ref := range op.Refs {
				locs, lerr := a.Index.Entries().GetBlobLocations(ref.BlobID)
				if lerr != nil {
					return sr, lerr
				}
				hasLive, hasNonLive := false, false
				for _, loc := range locs {
					if loc.GCState == manifest.BlobGCLive {
						hasLive = true
					} else {
						hasNonLive = true
					}
				}
				if hasNonLive && !hasLive {
					_, herr := a.Store.Head(ctx, rec.ReleaseTag, rec.AssetName)
					if herr == nil {
						_ = a.Manifest.MarkOutboxUploadedRemote(rec)
						return sr, fmt.Errorf("%w: seq %d references retired/deleted blob", engine.ErrOutboxBlobRetired, rec.Seq)
					}
					if errors.Is(herr, storage.ErrNotFound) && recoverOutbox {
						if rerr := a.Manifest.ReplaceOutboxWithNoop(ctx, rec.Seq); rerr != nil {
							return sr, rerr
						}
						sr.Warnings = append(sr.Warnings, fmt.Sprintf("replaced outbox seq %d with OpNoop", rec.Seq))
						break
					}
					return sr, fmt.Errorf("%w: seq %d references retired/deleted blob", engine.ErrOutboxBlobRetired, rec.Seq)
				}
			}
		}
	}
	pushed, err := a.Manifest.FlushOutbox(ctx)
	if err != nil {
		return sr, err
	}
	sr.EventsPushed = pushed
	return sr, nil
}

// runWithApp constructs App, guarantees app.Close() via defer even on RunE error,
// and executes fn.
func (rc *rootContext) runWithApp(ctx context.Context, prof appProfile, fn func(*App) error) error {
	app, err := rc.buildApp(ctx, prof)
	if err != nil {
		return err
	}
	defer app.Close()
	return fn(app)
}

func (rc *rootContext) buildApp(ctx context.Context, prof appProfile) (*App, error) {
	gf := rc.gf
	app := &App{}

	// 1. Resolve Config (scoped so offline / --local-store runs don't demand GHDRIVE_TOKEN).
	cfg, err := rc.loadScopedConfig(prof)
	if err != nil {
		return nil, err
	}
	app.Config = cfg
	// Register sensitive credential values for pre-serialization redaction and zero temp copies.
	if rc.logCore != nil {
		if !cfg.Token.IsEmpty() {
			tb := []byte(cfg.Token.Expose())
			rc.logCore.RegisterSecret(tb)
			zeroBytes(tb)
		}
		if !cfg.Key.IsEmpty() {
			kb := []byte(cfg.Key.Expose())
			rc.logCore.RegisterSecret(kb)
			zeroBytes(kb)
		}
	}
	app.StateDir = cfg.RepoStateDir()
	app.CacheDir = cfg.RepoCacheDir()
	if gf.stateDir != "" {
		app.StateDir = gf.stateDir
	}
	if gf.cacheDir != "" {
		app.CacheDir = gf.cacheDir
	}

	// 2. Open remote BlobStore if needed.
	if prof.NeedRemote {
		localDir := gf.localStore
		if localDir == "" {
			localDir = cfg.LocalStore
		}
		if localDir != "" {
			abs, err := filepath.Abs(localDir)
			if err != nil {
				return nil, err
			}
			st, err := storage.NewLocalFSStore(abs, storage.LocalFSOptions{})
			if err != nil {
				return nil, err
			}
			app.Store = st
		} else {
			gh, err := storage.NewGitHubReleaseStore(cfg, storage.GitHubOptions{
				Logger:        rc.logger,
				TPSLimit:      gf.tpsLimit,
				TPSLimitBurst: gf.tpsLimitBurst,
			})
			if err != nil {
				return nil, err
			}
			app.Store = gh
		}
		if gf.bwLimiter != nil {
			app.Store = storage.NewMeteredStore(app.Store, storage.MeterOptions{
				BW: gf.bwLimiter,
			})
		}
	}

	// 3. Acquire passphrase and open/validate Vault if NeedKey && !InitVault.
	if prof.NeedKey && !prof.InitVault {
		pw, err := rc.acquirePassphrase(cfg, false)
		if err != nil {
			app.Close()
			return nil, err
		}
		defer zeroBytes(pw)
		if rc.logCore != nil && len(pw) > 0 {
			rc.logCore.RegisterSecret(pw)
		}
		if app.Store == nil {
			app.Close()
			return nil, usageErr("remote store required to unlock vault")
		}
		vh, kr, err := manifest.OpenVault(ctx, app.Store, pw)
		if err != nil {
			app.Close()
			return nil, err
		}
		app.Vault = vh
		app.Keyring = kr
	}

	// 4. Open SQLite Index.
	if !prof.InitVault {
		idx, err := manifest.OpenIndex(app.StateDir)
		if err != nil {
			app.Close()
			return nil, err
		}
		app.Index = idx

		// Vault pinning check (prevents mixing index.db across different vaults).
		if app.Vault.VaultID != "" {
			pinned, ok, perr := idx.GetState("vault_id")
			if perr == nil {
				if ok && pinned != "" && pinned != app.Vault.VaultID {
					app.Close()
					return nil, fmt.Errorf("%w: local=%s remote=%s", ErrVaultMismatch, pinned, app.Vault.VaultID)
				}
				if !ok || pinned == "" {
					_ = idx.SetState("vault_id", app.Vault.VaultID)
				}
			}
			// Persist non-secret verified vault header for offline `ghdrive check`.
			if rawVH, merr := json.Marshal(app.Vault); merr == nil {
				_ = idx.SetState(manifest.VaultHeaderStateKey, string(rawVH))
			}
		}
	}

	// 5. Build Manifest Manager, Allocator, and Engine when remote is present.
	if app.Store != nil && app.Index != nil {
		app.Manifest = &manifest.Manager{
			Store:          app.Store,
			Keyring:        app.Keyring,
			Index:          app.Index,
			StateDir:       app.StateDir,
			DeviceID:       cfg.DeviceID,
			VolumeMaxAsset: cfg.VolumeMaxAssets,
			Logger:         rc.logger.With("component", "manifest"),
		}
		if app.Keyring != nil {
			alloc, err := volume.NewAllocator(app.Store, volume.AllocatorConfig{
				DeviceID: cfg.DeviceID,
				SoftCap:  cfg.VolumeMaxAssets,
				Logger:   rc.logger,
			})
			if err != nil {
				app.Close()
				return nil, err
			}
			app.Alloc = alloc

			po := pack.DefaultOptions()
			po.TempDir = app.CacheDir
			cfgCopy := cfg
			cfgCopy.StateDir = app.StateDir
			cfgCopy.CacheDir = app.CacheDir
			eng, err := engine.NewEngine(engine.EngineDeps{
				Config:   &cfgCopy,
				Keyring:  app.Keyring,
				Store:    app.Store,
				Manifest: app.Manifest,
				Alloc:    app.Alloc,
				PackOpts: po,
				Logger:   rc.logger,
			})
			if err != nil {
				app.Close()
				return nil, err
			}
			app.Engine = eng
		}
	}

	return app, nil
}

func (rc *rootContext) loadScopedConfig(prof appProfile) (config.Config, error) {
	gf := rc.gf
	opts := config.LoadOptions{
		EnvFile:          gf.envFile,
		Repo:             gf.repo,
		StateDir:         gf.stateDir,
		CacheDir:         gf.cacheDir,
		GitHubAPIBase:    gf.apiURL,
		GitHubUploadBase: gf.uploadURL,
		WarnFunc: func(msg string) {
			if !gf.quiet {
				fmt.Fprintf(rc.streams.Err, "warning: %s\n", msg)
			}
		},
	}

	// Deterministic isolated RepoKey for --local-store so two local stores never collide.
	if gf.localStore != "" {
		abs, err := filepath.Abs(gf.localStore)
		if err != nil {
			return config.Config{}, err
		}
		sum := sha256.Sum256([]byte(abs))
		repoName := "local-" + hex.EncodeToString(sum[:6])
		opts.Repo = "local/" + repoName
		if os.Getenv("GHDRIVE_TOKEN") == "" {
			opts.Token = "local-unused-token"
		}
		if opts.Key == "" && os.Getenv("GHDRIVE_KEY") == "" {
			opts.Key = "local-unused-placeholder"
		}
		cfg, err := config.Load(opts)
		if err != nil {
			return config.Config{}, err
		}
		// Only keep Key if user actually supplied one via env/file; otherwise clear placeholder.
		if os.Getenv("GHDRIVE_KEY") == "" && os.Getenv("GHDRIVE_KEY_FILE") == "" {
			cfg.Key = config.Secret{}
		}
		return cfg, nil
	}

	// Resolve whether the user has a key configured via env or dotenv file.
	hasConfiguredKey := os.Getenv("GHDRIVE_KEY") != "" || os.Getenv("GHDRIVE_KEY_FILE") != ""
	if !hasConfiguredKey {
		envPath := gf.envFile
		if envPath == "" {
			if _, statErr := os.Stat(config.DefaultEnvFile); statErr == nil {
				envPath = config.DefaultEnvFile
			} else if defCfg, dErr := config.DefaultConfigFilePath(); dErr == nil {
				envPath = defCfg
			}
		}
		if envPath != "" {
			if vals, perr := config.ParseDotEnv(envPath); perr == nil {
				if vals["GHDRIVE_KEY"] != "" || vals["GHDRIVE_KEY_FILE"] != "" {
					hasConfiguredKey = true
				}
			}
		}
	}

	// Allow --key-stdin or interactive prompt when no key is stored on disk.
	needKeyPlaceholder := false
	if !hasConfiguredKey && prof.NeedKey && (gf.keyStdin || rc.streams.IsTTYIn) {
		opts.Key = "prompt-or-stdin-placeholder"
		needKeyPlaceholder = true
	}

	cfg, err := config.Load(opts)
	if err == nil {
		if needKeyPlaceholder {
			cfg.Key = config.Secret{}
		}
		return cfg, nil
	}
	// Surface friendly cold-start hint on interactive TTY when no config exists.
	if (prof.NeedRemote || prof.NeedKey) && rc.streams.IsTTYErr && !gf.jsonOut && !gf.quiet {
		if errors.Is(err, config.ErrMissingRequired) {
			fmt.Fprintln(rc.streams.Err, "hint: Run 'ghdrive setup' to configure GHDrive.")
		}
	}
	if !prof.NeedRemote && !prof.NeedKey {
		// Retry with placeholder key/token so offline commands (ls/tree/status/doctor)
		// still resolve the real configured RepoStateDir instead of repos/__.
		offlineOpts := opts
		if !hasConfiguredKey {
			offlineOpts.Key = "offline-unused-placeholder"
		}
		if offlineCfg, oerr := config.Load(offlineOpts); oerr == nil {
			if !hasConfiguredKey {
				offlineCfg.Key = config.Secret{}
			}
			return offlineCfg, nil
		}
		home, _ := os.UserHomeDir()
		st := gf.stateDir
		if st == "" {
			st = filepath.Join(home, ".local", "state", "ghdrive")
		}
		ca := gf.cacheDir
		if ca == "" {
			ca = filepath.Join(home, ".cache", "ghdrive")
		}
		return config.Config{
			StateDir:        st,
			CacheDir:        ca,
			VolumeMaxAssets: config.DefaultVolumeMaxAssets,
		}, nil
	}
	return config.Config{}, err
}

func (rc *rootContext) acquirePassphrase(cfg config.Config, confirm bool) ([]byte, error) {
	if !rc.gf.keyStdin && !cfg.Key.IsEmpty() {
		raw := []byte(cfg.Key.Expose())
		out := make([]byte, len(raw))
		copy(out, raw)
		return out, nil
	}
	return readPassphrase(rc.streams, "Passphrase: ", rc.gf.keyStdin, confirm)
}

func (rc *rootContext) warnStaleIfNeeded(idx *manifest.Index, didSync bool) {
	if didSync || rc.gf.quiet || rc.gf.jsonOut || idx == nil {
		return
	}
	raw, ok, err := idx.GetState("last_synced_at")
	if err != nil || !ok || raw == "" {
		fmt.Fprintln(rc.streams.Err, "note: showing local cache (never synced); pass --sync to refresh")
		return
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return
	}
	if time.Since(t) > 15*time.Minute {
		fmt.Fprintf(rc.streams.Err, "note: local cache last synced %s ago; pass --sync to refresh\n", time.Since(t).Round(time.Minute))
	}
}
