package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
)

// Engine orchestrates Push, Pull, and StreamFile across S1–S6.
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
	start := e.now()
	res := TransferResult{DryRun: opts.DryRun}
	emit := e.makeEmitter(opts.OnProgress)

	if opts.LocalRoot == "" {
		return res, fmt.Errorf("%w: empty LocalRoot", ErrInvalidConfig)
	}
	if err := ValidateBackupConfig(opts.Backup, opts.RemotePrefix); err != nil {
		return res, err
	}
	filter, err := resolveFilter(opts.Filters, opts.FilterConfig, start)
	if err != nil {
		return res, err
	}

	// 1. Outbox-guarded Sync (S6 Contract #3).
	if opts.syncFirst() {
		emit(ProgressEvent{Time: e.now(), Phase: "sync"})
		if opts.DryRun {
			sr, err := e.deps.Manifest.SyncPull(ctx)
			if err != nil {
				return res, err
			}
			res.Warnings = append(res.Warnings, sr.Warnings...)
		} else {
			sr, err := e.outboxGuardedSync(ctx, opts.RecoverOutbox)
			if err != nil {
				return res, err
			}
			res.Warnings = append(res.Warnings, sr.Warnings...)
		}
	}

	// 2. Scan local tree.
	emit(ProgressEvent{Time: e.now(), Phase: "scan"})
	scan, err := scanLocal(opts, filter)
	if err != nil {
		return res, err
	}
	res.FilesScanned = len(scan.Files)
	res.Warnings = append(res.Warnings, scan.Warnings...)
	res.Errors = append(res.Errors, scan.Errors...)

	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return res, err
	}

	// 3. Unified 3-tier concurrent diff & classify into lanes (read-only on Push).
	seenLogical := make(map[string]struct{}, len(scan.Files))
	checkItems := make([]CheckItem, 0, len(scan.Files))
	for _, sf := range scan.Files {
		seenLogical[sf.LogicalPath] = struct{}{}
		remote, exists, gerr := e.deps.Manifest.Index.Entries().Get(sf.LogicalPath)
		if gerr != nil {
			res.Errors = append(res.Errors, TransferError{Op: "diff", Path: sf.LogicalPath, Cause: gerr})
			continue
		}
		checkItems = append(checkItems, CheckItem{
			LocalPath:   sf.LocalPath,
			LogicalPath: sf.LogicalPath,
			Remote:      remote,
			HasRemote:   exists,
		})
	}
	res.EffectiveMtimeWindow = opts.MtimeTolerance
	pushOutcomes := CheckPool(ctx, checkItems, CheckConfig{
		Direction:      CheckPush,
		Workers:        opts.Checkers,
		MtimeWindow:    opts.MtimeTolerance,
		ChecksumOnly:   opts.ChecksumDiff,
		SizeOnly:       opts.SizeOnly,
		NoHashFallback: opts.NoHashFallback,
		Overwrite:      true,
		DryRun:         opts.DryRun,
		HashKey:        ek.HashKey,
		PauseWait:      opts.PauseWait,
		OnProgress:     emit,
		Logger:         e.deps.Logger,
		Now:            e.now,
	})
	res.FilesChecked = len(checkItems)

	var emptyFiles, packFiles, standaloneFiles, chunkedFiles []ScannedFile
	scanByPath := make(map[string]ScannedFile, len(scan.Files))
	for _, sf := range scan.Files {
		scanByPath[sf.LogicalPath] = sf
	}
	for i, ci := range checkItems {
		out := pushOutcomes[i]
		res.BytesHashed += out.BytesHashed
		switch out.Decision {
		case DecisionError:
			res.Errors = append(res.Errors, TransferError{Op: "diff", Path: ci.LogicalPath, Cause: out.Err})
			continue
		case DecisionSkipFast:
			res.FilesSkipped++
			res.FilesSkippedFast++
			continue
		case DecisionSkipHash:
			res.FilesSkipped++
			res.FilesSkippedHash++
			continue
		}
		sf := scanByPath[ci.LogicalPath]
		mode, cerr := pack.ClassifySize(sf.Size, e.deps.PackOpts)
		if cerr != nil {
			res.Errors = append(res.Errors, TransferError{Op: "classify", Path: sf.LogicalPath, Cause: cerr})
			continue
		}
		res.FilesPlanned++
		switch mode {
		case pack.PlacementEmpty:
			emptyFiles = append(emptyFiles, sf)
		case pack.PlacementPack:
			packFiles = append(packFiles, sf)
		case pack.PlacementStandalone:
			standaloneFiles = append(standaloneFiles, sf)
		case pack.PlacementChunked:
			chunkedFiles = append(chunkedFiles, sf)
		}
	}

	// Compute candidate DeleteRemote paths upfront so DryRun reports exact counts & safety gates.
	var deletePaths []string
	var deleteErr error
	if opts.DeleteRemote {
		deletePaths, deleteErr = e.planRemoteDeletes(opts, filter, scan, seenLogical)
		if deleteErr != nil {
			res.Warnings = append(res.Warnings, deleteErr.Error())
		}
	}

	if opts.DryRun {
		res.FilesDeleted = len(deletePaths)
		res.Duration = e.now().Sub(start)
		if deleteErr != nil {
			return res, deleteErr
		}
		return res, nil
	}

	maxDisk := opts.MaxStagingDiskBytes
	if maxDisk <= 0 {
		maxDisk = DefaultMaxStagingDisk
	}
	run, err := NewRunTempDir(e.tmp, maxDisk)
	if err != nil {
		return res, err
	}
	defer run.Close()

	devProfile := DetectDeviceProfile()
	if opts.MaxRAMBuffer <= 0 {
		opts.MaxRAMBuffer = devProfile.MaxRAMBuffer
	}
	workers := opts.UploadWorkers
	if workers <= 0 {
		workers = devProfile.UploadWorkers
	}
	workers = clampInt(workers, devProfile.UploadWorkers, 1, 16)
	_ = runtime.GOMAXPROCS(0)

	committer := newBatchCommitter(e.deps.Manifest, e.now, opts)
	var stats uploadStats
	var errsMu sync.Mutex
	addErr := func(te TransferError) {
		errsMu.Lock()
		res.Errors = append(res.Errors, te)
		errsMu.Unlock()
	}

	// Compute total planned bytes upfront for accurate progress % and ETA.
	var bytesPlanned int64
	for _, sf := range emptyFiles {
		bytesPlanned += sf.Size
	}
	for _, sf := range packFiles {
		bytesPlanned += sf.Size
	}
	for _, sf := range standaloneFiles {
		bytesPlanned += sf.Size
	}
	for _, sf := range chunkedFiles {
		bytesPlanned += sf.Size
	}
	startPhase := "upload"
	if len(packFiles) > 0 {
		startPhase = "pack"
	}
	emit(ProgressEvent{
		Time:         e.now(),
		Phase:        startPhase,
		BytesTotal:   bytesPlanned,
		FilesDone:    0,
		FilesTotal:   res.FilesPlanned,
		ChecksDone:   res.FilesChecked,
		ChecksTotal:  res.FilesChecked,
		FilesSkipped: res.FilesSkipped,
	})

	// 4a. Empty files -> direct OpPut.
	for _, sf := range emptyFiles {
		if ctx.Err() != nil {
			break
		}
		op := emptyFileOp(sf, ek.HashKey)
		if cerr := committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}, filesDone: 1}); cerr != nil {
			addErr(TransferError{Op: "commit", Path: sf.LogicalPath, Cause: cerr})
			break
		}
		stats.filesDone.Add(1)
	}
	// Empty dirs if requested.
	for _, d := range scan.EmptyDirs {
		if ctx.Err() != nil {
			break
		}
		op := manifest.EventOp{
			Kind:      manifest.OpPut,
			Path:      d,
			EntryKind: manifest.KindDir,
			Mode:      0o755,
			ModTimeNS: e.now().UnixNano(),
		}
		if cerr := committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}}); cerr != nil {
			addErr(TransferError{Op: "commit", Path: d, Cause: cerr})
			break
		}
	}

	// Apply deterministic --order-by to Push lanes (preserves pack density).
	sortScannedFiles(packFiles, opts.OrderBy)
	sortScannedFiles(standaloneFiles, opts.OrderBy)
	sortScannedFiles(chunkedFiles, opts.OrderBy)

	// 4b + 4c. Unified concurrent upload pool: run pack lane (<64 MiB) and
	// standalone/chunked lane (>=64 MiB) concurrently sharing one bounded
	// semaphore so videos start immediately without waiting for pack tail drain.
	largeWork := append(standaloneFiles, chunkedFiles...)
	sortScannedFiles(largeWork, opts.OrderBy)
	uploadSem := make(chan struct{}, workers)
	var laneWG sync.WaitGroup

	if len(packFiles) > 0 && ctx.Err() == nil && !opts.Budget.Tripped() {
		laneWG.Add(1)
		go func() {
			defer laneWG.Done()
			for _, te := range e.uploadPackGroup(ctx, run, packFiles, committer, &stats, opts, emit, uploadSem) {
				addErr(te)
			}
		}()
	}

	if len(largeWork) > 0 && ctx.Err() == nil && !opts.Budget.Tripped() {
		ch := make(chan ScannedFile, 1)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for sf := range ch {
					if ctx.Err() != nil {
						return
					}
					select {
					case uploadSem <- struct{}{}:
					case <-ctx.Done():
						return
					}
					var uerr error
					if sf.Size >= e.deps.PackOpts.ChunkSize {
						uerr = e.uploadChunked(ctx, run, sf, committer, &stats, opts, emit)
					} else {
						uerr = e.uploadStandalone(ctx, run, sf, committer, &stats, opts, emit)
					}
					<-uploadSem
					if uerr != nil {
						stats.filesFailed.Add(1)
						addErr(TransferError{Op: "upload", Path: sf.LogicalPath, Cause: uerr})
						cl, cw := stats.liveTotals()
						emit(ProgressEvent{
							Time:         e.now(),
							Phase:        "upload",
							LogicalPath:  sf.LogicalPath,
							BytesDone:    cl,
							BytesWire:    cw,
							BytesDeduped: stats.bytesSavedDedup.Load(),
							FilesDone:    int(stats.filesDone.Load()),
							ItemID:       sf.LogicalPath,
							ItemState:    "error",
							Err:          uerr.Error(),
						})
					}
				}
			}()
		}
	dispatch:
		for _, sf := range largeWork {
			if err := pauseIfNeeded(ctx, opts.PauseWait); err != nil {
				break dispatch
			}
			if opts.Budget.Tripped() {
				break dispatch
			}
			if opts.Budget != nil {
				if opts.Budget.Mode() == CutoffCautious {
					resv, ok := opts.Budget.TryReserve(sf.Size)
					if !ok {
						opts.Budget.MarkSkippedOversize()
						e.deps.Logger.Warn("skipping file exceeding remaining cautious --max-transfer budget", "path", sf.LogicalPath, "size", sf.Size)
						continue
					}
					resv.Release()
				}
			}
			select {
			case ch <- sf:
			case <-ctx.Done():
				break dispatch
			}
		}
		close(ch)
		wg.Wait()
	}
	laneWG.Wait()

	// 5. Final flush (grace context on first Ctrl+C; aborted by ShutdownCtx if provided).
	flushCtx := ctx
	if ctx.Err() != nil {
		timeout := opts.ShutdownTimeout
		if timeout <= 0 {
			timeout = DefaultShutdownTimeout
		}
		base := context.Background()
		if opts.ShutdownCtx != nil {
			base = opts.ShutdownCtx
		}
		var cancel context.CancelFunc
		flushCtx, cancel = context.WithTimeout(base, timeout)
		defer cancel()
	}
	if ferr := committer.flush(flushCtx); ferr != nil {
		addErr(TransferError{Op: "commit-flush", Cause: ferr})
	}

	// 6. Deferred DeleteRemote barrier (only if ZERO upload/scan errors).
	var finalErr error
	if opts.DeleteRemote {
		switch {
		case deleteErr != nil:
			finalErr = deleteErr
		case opts.Budget.Tripped():
			finalErr = ErrMaxTransferReached
			res.Warnings = append(res.Warnings, "DeleteRemote aborted because --max-transfer was reached")
		case len(res.Errors) > 0:
			finalErr = fmt.Errorf("%w: upload errors occurred; refusing to delete remote files", ErrDeleteAborted)
		case ctx.Err() != nil:
			finalErr = ctx.Err()
		case len(deletePaths) > 0:
			ops := make([]manifest.EventOp, 0, len(deletePaths))
			backedUp := 0
			for _, p := range deletePaths {
				if opts.Backup.Enabled() {
					old, exists, gerr := e.deps.Manifest.Index.Entries().Get(p)
					if gerr != nil {
						finalErr = gerr
						break
					}
					if exists && old.Kind == manifest.KindFile {
						bp, berr := opts.Backup.BackupPath(p)
						if berr != nil {
							finalErr = berr
							break
						}
						ops = append(ops, backupMoveOp(p, bp, old))
						backedUp++
						continue
					}
				}
				ops = append(ops, manifest.EventOp{Kind: manifest.OpDelete, Path: p})
			}
			if finalErr == nil {
				if cerr := committer.add(ctx, commitUnit{ops: ops}); cerr != nil {
					finalErr = cerr
				} else if ferr := committer.flush(ctx); ferr != nil {
					finalErr = ferr
				} else {
					res.FilesDeleted = len(deletePaths)
					res.FilesBackedUp += backedUp
					emit(ProgressEvent{Time: e.now(), Phase: "delete", Message: fmt.Sprintf("deleted %d remote files", len(deletePaths))})
				}
			}
		}
	}

	evCount, _ := committer.stats()
	res.FilesBackedUp += committer.backedUp()
	res.FilesDone = int(stats.filesDone.Load())
	res.FilesFailed = int(stats.filesFailed.Load())
	res.BlobsUploaded = int(stats.blobsUploaded.Load())
	res.BlobsDeduped = int(stats.blobsDeduped.Load())
	res.BytesLogical = stats.bytesLogical.Load()
	res.BytesWire = stats.bytesWire.Load()
	res.BytesSavedDedup = stats.bytesSavedDedup.Load()
	res.EventsCommitted = evCount
	res.Duration = e.now().Sub(start)
	if opts.Budget.Tripped() {
		res.LimitReached = true
		res.FilesSkippedLimit = opts.Budget.SkippedOversize()
		if finalErr == nil && ctx.Err() == nil {
			finalErr = ErrMaxTransferReached
		}
	}

	emit(ProgressEvent{
		Time:         e.now(),
		Phase:        "done",
		BytesDone:    res.BytesLogical,
		BytesTotal:   bytesPlanned,
		BytesWire:    res.BytesWire,
		BytesDeduped: res.BytesSavedDedup,
		FilesDone:    res.FilesDone,
		FilesTotal:   res.FilesPlanned,
		ChecksDone:   res.FilesChecked,
		ChecksTotal:  res.FilesChecked,
		FilesSkipped: res.FilesSkipped,
		ErrorsCount:  len(res.Errors),
	})
	if finalErr != nil {
		return res, finalErr
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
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

func (e *Engine) planRemoteDeletes(
	opts PushOptions,
	filter *Filter,
	scan ScanResult,
	seenLogical map[string]struct{},
) ([]string, error) {
	if scan.HasScanError && !opts.AllowDeleteOnScanError {
		return nil, fmt.Errorf("%w: scan errors present; refusing DeleteRemote", ErrDeleteAborted)
	}
	if scan.RootExcluded {
		return nil, fmt.Errorf("%w: LocalRoot excluded by marker file; refusing DeleteRemote", ErrDeleteAborted)
	}
	if len(scan.Files) == 0 && !opts.AllowEmptyRootDelete {
		return nil, fmt.Errorf("%w: empty LocalRoot; refusing DeleteRemote", ErrDeleteAborted)
	}
	prefix := normalizeRemotePrefix(opts.RemotePrefix)
	all, err := e.deps.Manifest.Index.Entries().ListAll(false)
	if err != nil {
		return nil, err
	}
	var toDelete []string
	for _, ent := range all {
		if ent.Kind != manifest.KindFile {
			continue
		}
		if prefix != "" && ent.Path != prefix && !strings.HasPrefix(ent.Path, prefix+"/") {
			continue
		}
		// Unconditionally protect BackupConfig.Dir (never overridden by --delete-excluded).
		if opts.Backup.IsInBackupDir(ent.Path) {
			continue
		}
		if _, seen := seenLogical[ent.Path]; seen {
			continue
		}
		if !opts.DeleteExcluded {
			if _, excl := scan.ExcludedPaths[ent.Path]; excl {
				continue
			}
			if IsInExcludedDir(ent.Path, scan.ExcludedDirs, scan.RootExcluded) {
				continue
			}
			if !filter.MatchMeta(ent.Path, ent.Size, ent.ModTimeNS) {
				continue
			}
		}
		toDelete = append(toDelete, ent.Path)
	}
	maxDel := opts.MaxDelete
	if maxDel == 0 {
		maxDel = DefaultMaxDelete
	}
	if maxDel > 0 && len(toDelete) > maxDel {
		return nil, fmt.Errorf("%w: %d deletions exceed MaxDelete %d", ErrDeleteAborted, len(toDelete), maxDel)
	}
	return toDelete, nil
}

// Pull downloads remote files under RemotePrefix into LocalRoot using
// frame-aligned read coalescing, symlink containment, case-collision checks,
// and keyed-BLAKE3 verification before atomic rename.
func (e *Engine) Pull(ctx context.Context, opts PullOptions) (TransferResult, error) {
	start := e.now()
	res := TransferResult{DryRun: opts.DryRun}
	emit := e.makeEmitter(opts.OnProgress)

	if opts.LocalRoot == "" {
		return res, fmt.Errorf("%w: empty LocalRoot", ErrInvalidConfig)
	}
	if opts.syncFirst() {
		emit(ProgressEvent{Time: e.now(), Phase: "sync"})
		sr, err := e.deps.Manifest.SyncPull(ctx)
		if err != nil {
			return res, err
		}
		res.Warnings = append(res.Warnings, sr.Warnings...)
	}

	// Pre-flight S5 tree conflict gate.
	conflicts, err := e.deps.Manifest.Index.Entries().ValidateTreeConflicts()
	if err != nil {
		return res, err
	}
	if len(conflicts) > 0 {
		return res, fmt.Errorf("%w: %d conflict(s) detected (first: %s)", ErrTreeConflict, len(conflicts), conflicts[0].FilePath)
	}

	rootAbs, err := filepath.Abs(opts.LocalRoot)
	if err != nil {
		return res, err
	}
	if !opts.DryRun {
		if err := os.MkdirAll(rootAbs, 0o755); err != nil {
			return res, err
		}
	}

	prefix := normalizeRemotePrefix(opts.RemotePrefix)
	filter, err := resolveFilter(opts.Filters, opts.FilterConfig, start)
	if err != nil {
		return res, err
	}
	all, err := e.deps.Manifest.Index.Entries().ListAll(false)
	if err != nil {
		return res, err
	}

	// Pre-pass: collect remote directories containing an --exclude-if-present marker file.
	var excludedDirs map[string]struct{}
	rootExcluded := false
	if markers := filter.Markers(); len(markers) > 0 {
		markerSet := make(map[string]struct{}, len(markers))
		for _, m := range markers {
			markerSet[m] = struct{}{}
		}
		excludedDirs = make(map[string]struct{})
		for _, ent := range all {
			if ent.Kind != manifest.KindFile {
				continue
			}
			parent, base := manifest.SplitParentName(ent.Path)
			if _, ok := markerSet[base]; !ok {
				continue
			}
			if parent == prefix {
				rootExcluded = true
			} else if prefix == "" && parent == "" {
				rootExcluded = true
			} else if prefix == "" || strings.HasPrefix(parent, prefix+"/") {
				excludedDirs[parent] = struct{}{}
			}
		}
	}

	var targets []pullTarget
	for _, ent := range all {
		if ent.Kind != manifest.KindFile {
			continue
		}
		if IsInExcludedDir(ent.Path, excludedDirs, rootExcluded) {
			continue
		}
		var rel string
		if prefix == "" {
			rel = ent.Path
		} else if ent.Path == prefix {
			rel = filepath.Base(ent.Path)
		} else if strings.HasPrefix(ent.Path, prefix+"/") {
			rel = strings.TrimPrefix(ent.Path, prefix+"/")
		} else {
			continue
		}
		if !filter.MatchMeta(ent.Path, ent.Size, ent.ModTimeNS) {
			continue
		}
		if err := manifest.ValidateLogicalPath(rel); err != nil {
			return res, fmt.Errorf("%w: %s", ErrSymlinkEscape, rel)
		}
		targets = append(targets, pullTarget{
			Entry:     ent,
			LocalPath: filepath.Join(rootAbs, filepath.FromSlash(rel)),
			RelPath:   rel,
		})
	}
	res.FilesScanned = len(targets)

	// Case-folded collision gate.
	if err := verifyNoCaseCollision(targets); err != nil {
		return res, err
	}

	// Symlink containment gate via os.Root.
	if !opts.DryRun {
		root, err := os.OpenRoot(rootAbs)
		if err != nil {
			return res, err
		}
		for _, t := range targets {
			if err := checkContainment(root, t.RelPath); err != nil {
				_ = root.Close()
				return res, err
			}
		}
		_ = root.Close()
	}

	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return res, err
	}

	// Pre-check ModifyWindow auto-probe (Pull, !DryRun, !SizeOnly, !ChecksumVerify, MtimeTolerance unset).
	effectiveWindow := opts.MtimeTolerance
	if !opts.DryRun && !opts.SizeOnly && !opts.ChecksumVerify && !opts.MtimeToleranceSet {
		if probed, perr := probeModifyWindow(rootAbs); perr != nil {
			e.deps.Logger.Debug("mtime modify-window probe failed; falling back to 0", "root", rootAbs, "err", perr)
		} else {
			effectiveWindow = probed
		}
	}
	res.EffectiveMtimeWindow = effectiveWindow

	// Unified 3-tier concurrent check (preserves deterministic order for planner.go).
	checkItems := make([]CheckItem, len(targets))
	for i, t := range targets {
		checkItems[i] = CheckItem{
			LocalPath:   t.LocalPath,
			LogicalPath: t.RelPath,
			Remote:      t.Entry,
			HasRemote:   true,
		}
	}
	pullOutcomes := CheckPool(ctx, checkItems, CheckConfig{
		Direction:       CheckPull,
		Workers:         opts.Checkers,
		MtimeWindow:     effectiveWindow,
		ChecksumOnly:    opts.ChecksumVerify,
		SizeOnly:        opts.SizeOnly,
		NoHashFallback:  opts.NoHashFallback,
		NoUpdateModtime: opts.NoUpdateModtime,
		Overwrite:       opts.overwrite(),
		DryRun:          opts.DryRun,
		HashKey:         ek.HashKey,
		PauseWait:       opts.PauseWait,
		OnProgress:      emit,
		Logger:          e.deps.Logger,
		Now:             e.now,
	})
	res.FilesChecked = len(checkItems)

	var needed []pullTarget
	for i, t := range targets {
		out := pullOutcomes[i]
		res.BytesHashed += out.BytesHashed
		if out.MtimeHealed {
			res.MtimesHealed++
		}
		switch out.Decision {
		case DecisionError:
			res.Errors = append(res.Errors, TransferError{Op: "diff", Path: t.Entry.Path, Cause: out.Err})
		case DecisionSkipFast:
			res.FilesSkipped++
			res.FilesSkippedFast++
		case DecisionSkipHash:
			res.FilesSkipped++
			res.FilesSkippedHash++
		case DecisionSkipConflict:
			res.FilesSkipped++
		case DecisionTransfer:
			needed = append(needed, t)
		}
	}
	res.FilesPlanned = len(needed)

	plan, err := buildPullPlan(needed, e.deps.Manifest.Index, crypto.DefaultFrameSize, e.deps.Store.Capabilities().SupportsRange, opts)
	if err != nil {
		return res, err
	}
	// Apply deterministic --order-by after buildPullPlan to preserve frame coalescing.
	sortBlobPlans(plan.BlobPlans, opts.OrderBy)
	sortPullTargets(plan.ChunkedFiles, opts.OrderBy)
	for _, bp := range plan.BlobPlans {
		if bp.Warning != "" {
			res.Warnings = append(res.Warnings, bp.Warning)
		}
	}

	if opts.DryRun {
		res.Duration = e.now().Sub(start)
		return res, nil
	}

	run, err := NewRunTempDir(e.tmp, DefaultMaxStagingDisk)
	if err != nil {
		return res, err
	}
	defer run.Close()

	var stats downloadStats
	var warnMtime atomic.Bool
	var errsMu sync.Mutex
	addErr := func(te TransferError) {
		errsMu.Lock()
		res.Errors = append(res.Errors, te)
		errsMu.Unlock()
	}

	var bytesPlanned int64
	for _, t := range needed {
		bytesPlanned += t.Entry.Size
	}
	emit(ProgressEvent{
		Time:         e.now(),
		Phase:        "pull",
		BytesTotal:   bytesPlanned,
		FilesDone:    0,
		FilesTotal:   res.FilesPlanned,
		ChecksDone:   res.FilesChecked,
		ChecksTotal:  res.FilesChecked,
		FilesSkipped: res.FilesSkipped,
	})

	// 1. Empty files.
	for _, t := range plan.EmptyFiles {
		if err := os.MkdirAll(filepath.Dir(t.LocalPath), 0o755); err != nil {
			addErr(TransferError{Op: "mkdir", Path: t.Entry.Path, Cause: err})
			continue
		}
		f, err := os.OpenFile(t.LocalPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, sanitizeMode(t.Entry.Mode))
		if err != nil {
			addErr(TransferError{Op: "create", Path: t.Entry.Path, Cause: err})
			continue
		}
		_ = f.Close()
		if t.Entry.ModTimeNS > 0 {
			mt := time.Unix(0, t.Entry.ModTimeNS)
			_ = os.Chtimes(t.LocalPath, mt, mt)
		}
		stats.filesDone.Add(1)
	}

	// 2. Pack / standalone blob plans (bounded concurrency).
	workers := clampInt(opts.DownloadWorkers, DefaultDownloadWorkers, 1, 16)
	if len(plan.BlobPlans) > 0 && ctx.Err() == nil {
		maxPacks := opts.MaxConcurrentPacks
		if maxPacks <= 0 {
			maxPacks = DefaultMaxConcPacks
		}
		if workers > maxPacks && maxPacks > 0 {
			workers = maxPacks
		}
		ch := make(chan blobFetchPlan, 1)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for bp := range ch {
					if ctx.Err() != nil {
						return
					}
					var berr error
					if bp.Kind == planRangePack {
						berr = e.executeRangeBlob(ctx, bp, run, &stats, ek.HashKey, opts, &warnMtime)
					} else {
						berr = e.executeFullBlob(ctx, bp, run, &stats, ek.HashKey, &warnMtime)
					}
					if berr != nil {
						stats.filesFailed.Add(int64(len(bp.Items)))
						addErr(TransferError{Op: "download", BlobID: fmt.Sprintf("%x", bp.BlobID[:8]), Cause: berr})
					}
				}
			}()
		}
	dispatchBP:
		for _, bp := range plan.BlobPlans {
			if err := pauseIfNeeded(ctx, opts.PauseWait); err != nil {
				break dispatchBP
			}
			if opts.Budget.Tripped() {
				break dispatchBP
			}
			select {
			case ch <- bp:
			case <-ctx.Done():
				break dispatchBP
			}
		}
		close(ch)
		wg.Wait()
	}

	// 3. Multi-chunk files with .ghdrive-part resume.
	for _, t := range plan.ChunkedFiles {
		if err := pauseIfNeeded(ctx, opts.PauseWait); err != nil {
			break
		}
		if opts.Budget.Tripped() {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if cerr := e.executeChunked(ctx, t, &stats, ek.HashKey, &warnMtime, opts.PauseWait); cerr != nil {
			stats.filesFailed.Add(1)
			addErr(TransferError{Op: "download-chunked", Path: t.Entry.Path, Cause: cerr})
		}
	}

	if warnMtime.Load() {
		res.Warnings = append(res.Warnings, "destination filesystem truncated file mtime precision; consider --mtime-tolerance or --size-only on future pushes")
	}

	res.FilesDone = int(stats.filesDone.Load())
	res.FilesFailed = int(stats.filesFailed.Load())
	res.BlobsDownloaded = int(stats.blobsDownloaded.Load())
	res.RangeRequests = int(stats.rangeRequests.Load())
	res.RangeFallbacks = int(stats.rangeFallbacks.Load())
	res.ReplicaFailover = int(stats.replicaFailover.Load())
	res.PartChunksResumed = int(stats.partChunksResumed.Load())
	res.BytesLogical = stats.bytesLogical.Load()
	res.BytesWire = stats.bytesWire.Load()
	res.Duration = e.now().Sub(start)
	if opts.Budget.Tripped() {
		res.LimitReached = true
		res.FilesSkippedLimit = opts.Budget.SkippedOversize()
	}

	emit(ProgressEvent{
		Time:         e.now(),
		Phase:        "done",
		BytesDone:    res.BytesLogical,
		BytesTotal:   bytesPlanned,
		BytesWire:    res.BytesWire,
		FilesDone:    res.FilesDone,
		FilesTotal:   res.FilesPlanned,
		ChecksDone:   res.FilesChecked,
		ChecksTotal:  res.FilesChecked,
		FilesSkipped: res.FilesSkipped,
		ErrorsCount:  len(res.Errors),
	})
	if opts.Budget.Tripped() && ctx.Err() == nil {
		return res, ErrMaxTransferReached
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
}
