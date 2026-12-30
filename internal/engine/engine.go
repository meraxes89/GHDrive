package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
)

// Engine orchestrates Push, Pull, and StreamFile across S1–S6 using immutable
// dependencies and ephemeral per-run state structs (pushRun / pullRun).
type Engine struct {
	deps EngineDeps
	tmp  string
}

// NewEngine validates dependencies and prepares CacheDir/tmp (0700).
func NewEngine(deps EngineDeps) (*Engine, error) {
	if deps.Config == nil || deps.Keyring == nil || deps.Store == nil || deps.Manifest == nil || deps.Alloc == nil {
		return nil, fmt.Errorf("%w: all EngineDeps fields are required", ErrInvalidConfig)
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	deps.Logger = deps.Logger.With("component", "engine")
	opts, err := deps.PackOpts.WithDefaults()
	if err != nil {
		return nil, fmt.Errorf("%w: pack opts: %v", ErrInvalidConfig, err)
	}
	deps.PackOpts = opts

	maxPack := opts.PackSize
	frameSize := uint32(opts.FrameSize)
	frames := (maxPack + int64(frameSize) - 1) / int64(frameSize)
	if frames == 0 {
		frames = 1
	}
	maxEnc := int64(crypto.HeaderSize) + frames*crypto.EncFrameStride(frameSize)
	if maxAsset := deps.Store.Capabilities().MaxAssetSize; maxAsset > 0 && maxEnc > maxAsset {
		return nil, fmt.Errorf("%w: encoded max pack %d exceeds backend max asset %d", ErrInvalidConfig, maxEnc, maxAsset)
	}

	tmpDir := filepath.Join(deps.Config.CacheDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	return &Engine{deps: deps, tmp: tmpDir}, nil
}

func (e *Engine) now() time.Time {
	if e.deps.Now != nil {
		return e.deps.Now()
	}
	return time.Now()
}

func pauseIfNeeded(ctx context.Context, pauseWait func(context.Context) error) error {
	if pauseWait == nil {
		return ctx.Err()
	}
	return pauseWait(ctx)
}

func (e *Engine) makeEmitter(cb func(ProgressEvent)) func(ProgressEvent) {
	if cb == nil {
		return func(ProgressEvent) {}
	}
	var mu sync.Mutex
	var last time.Time
	var lastPhase string
	return func(ev ProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		phaseChanged := ev.Phase != "" && ev.Phase != lastPhase
		immediate := phaseChanged || ev.Phase == "sync" || ev.Phase == "scan" || ev.Phase == "commit" || ev.Phase == "done" || ev.Phase == "delete" || ev.Err != "" || ev.ItemState == "done" || ev.ItemState == "error"
		if !immediate && !last.IsZero() && ev.Time.Sub(last) < 100*time.Millisecond {
			return
		}
		last = ev.Time
		if ev.Phase != "" {
			lastPhase = ev.Phase
		}
		cb(ev)
	}
}

// Push scans LocalRoot, diffs against the manifest, uploads changed files via
// pack/standalone/chunked lanes, commits in batches, and runs the deferred
// DeleteRemote barrier when requested and safe.
func (e *Engine) Push(ctx context.Context, opts PushOptions) (TransferResult, error) {
	pr := &pushRun{
		eng:   e,
		opts:  opts,
		emit:  e.makeEmitter(opts.OnProgress),
		start: e.now(),
		res:   TransferResult{DryRun: opts.DryRun},
		stats: &uploadStats{},
	}
	return pr.execute(ctx)
}

// Pull downloads remote files under RemotePrefix into LocalRoot using
// frame-aligned read coalescing, symlink containment, case-collision checks,
// and keyed-BLAKE3 verification before atomic rename.
func (e *Engine) Pull(ctx context.Context, opts PullOptions) (TransferResult, error) {
	pr := &pullRun{
		eng:   e,
		opts:  opts,
		emit:  e.makeEmitter(opts.OnProgress),
		start: e.now(),
		res:   TransferResult{DryRun: opts.DryRun},
	}
	return pr.execute(ctx)
}

func resolveFilter(rules []FilterRule, fc *FilterConfig, now time.Time) (*Filter, error) {
	if fc == nil {
		return NewFilter(rules), nil
	}
	cfg := *fc
	if len(cfg.Rules) == 0 && len(rules) > 0 {
		cfg.Rules = rules
	}
	if cfg.Now.IsZero() {
		cfg.Now = now
	}
	return NewFilterFromConfig(cfg, now)
}
