package engine

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
)

// pushRun isolates all ephemeral per-invocation state for Engine.Push.
type pushRun struct {
	eng   *Engine
	opts  PushOptions
	emit  func(ProgressEvent)
	start time.Time
	res   TransferResult
	stats *uploadStats

	errsMu sync.Mutex
}

func (p *pushRun) addErr(te TransferError) {
	p.errsMu.Lock()
	p.res.Errors = append(p.res.Errors, te)
	p.errsMu.Unlock()
}

func (p *pushRun) execute(ctx context.Context) (TransferResult, error) {
	e := p.eng
	opts := p.opts
	emit := p.emit

	if opts.LocalRoot == "" {
		return p.res, fmt.Errorf("%w: empty LocalRoot", ErrInvalidConfig)
	}
	if err := ValidateBackupConfig(opts.Backup, opts.RemotePrefix); err != nil {
		return p.res, err
	}
	filter, err := resolveFilter(opts.Filters, opts.FilterConfig, p.start)
	if err != nil {
		return p.res, err
	}

	// 1. Outbox-guarded Sync (S6 Contract #3).
	if opts.syncFirst() {
		emit(ProgressEvent{Time: e.now(), Phase: "sync"})
		if opts.DryRun {
			sr, err := e.deps.Manifest.SyncPull(ctx)
			if err != nil {
				return p.res, err
			}
			p.res.Warnings = append(p.res.Warnings, sr.Warnings...)
		} else {
			sr, err := e.outboxGuardedSync(ctx, opts.RecoverOutbox)
			if err != nil {
				return p.res, err
			}
			p.res.Warnings = append(p.res.Warnings, sr.Warnings...)
		}
	}

	// 2. Scan local tree.
	emit(ProgressEvent{Time: e.now(), Phase: "scan"})
	scan, err := scanLocal(opts, filter)
	if err != nil {
		return p.res, err
	}
	p.res.FilesScanned = len(scan.Files)
	p.res.Warnings = append(p.res.Warnings, scan.Warnings...)
	p.res.Errors = append(p.res.Errors, scan.Errors...)

	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return p.res, err
	}

	// 3. Unified 3-tier concurrent diff & classify into lanes (read-only on Push).
	seenLogical := make(map[string]struct{}, len(scan.Files))
	checkItems := make([]CheckItem, 0, len(scan.Files))
	for _, sf := range scan.Files {
		seenLogical[sf.LogicalPath] = struct{}{}
		remote, exists, gerr := e.deps.Manifest.Index.Entries().Get(sf.LogicalPath)
		if gerr != nil {
			p.res.Errors = append(p.res.Errors, TransferError{Op: "diff", Path: sf.LogicalPath, Cause: gerr})
			continue
		}
		checkItems = append(checkItems, CheckItem{
			LocalPath:   sf.LocalPath,
			LogicalPath: sf.LogicalPath,
			Remote:      remote,
			HasRemote:   exists,
		})
	}
	p.res.EffectiveMtimeWindow = opts.MtimeTolerance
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
	p.res.FilesChecked = len(checkItems)

	var emptyFiles, packFiles, standaloneFiles, chunkedFiles []ScannedFile
	scanByPath := make(map[string]ScannedFile, len(scan.Files))
	for _, sf := range scan.Files {
		scanByPath[sf.LogicalPath] = sf
	}
	for i, ci := range checkItems {
		out := pushOutcomes[i]
		p.res.BytesHashed += out.BytesHashed
		switch out.Decision {
		case DecisionError:
			p.res.Errors = append(p.res.Errors, TransferError{Op: "diff", Path: ci.LogicalPath, Cause: out.Err})
			continue
		case DecisionSkipFast:
			p.res.FilesSkipped++
			p.res.FilesSkippedFast++
			continue
		case DecisionSkipHash:
			p.res.FilesSkipped++
			p.res.FilesSkippedHash++
			continue
		}
		sf := scanByPath[ci.LogicalPath]
		mode, cerr := pack.ClassifySize(sf.Size, e.deps.PackOpts)
		if cerr != nil {
			p.res.Errors = append(p.res.Errors, TransferError{Op: "classify", Path: sf.LogicalPath, Cause: cerr})
			continue
		}
		p.res.FilesPlanned++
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
		deletePaths, deleteErr = p.planRemoteDeletes(filter, scan, seenLogical)
		if deleteErr != nil {
			p.res.Warnings = append(p.res.Warnings, deleteErr.Error())
		}
	}

	if opts.DryRun {
		p.res.FilesDeleted = len(deletePaths)
		p.res.Duration = e.now().Sub(p.start)
		if deleteErr != nil {
			return p.res, deleteErr
		}
		return p.res, nil
	}

	maxDisk := opts.MaxStagingDiskBytes
	if maxDisk <= 0 {
		maxDisk = DefaultMaxStagingDisk
	}
	run, err := NewRunTempDir(e.tmp, maxDisk)
	if err != nil {
		return p.res, err
	}
	defer run.Close()

	devProfile := DetectDeviceProfile()
	if opts.MaxRAMBuffer <= 0 {
		opts.MaxRAMBuffer = devProfile.MaxRAMBuffer
	}
	p.opts = opts
	workers := opts.UploadWorkers
	if workers <= 0 {
		workers = devProfile.UploadWorkers
	}
	workers = clampInt(workers, devProfile.UploadWorkers, 1, 16)

	committer := newBatchCommitter(e.deps.Manifest, e.now, opts)
	bu := blobUploader{
		deps:  e.deps,
		run:   run,
		stats: p.stats,
		opts:  opts,
		now:   e.now,
	}

	var bytesPlanned int64
	for _, group := range [][]ScannedFile{emptyFiles, packFiles, standaloneFiles, chunkedFiles} {
		for _, sf := range group {
			bytesPlanned += sf.Size
		}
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
		FilesTotal:   p.res.FilesPlanned,
		ChecksDone:   p.res.FilesChecked,
		ChecksTotal:  p.res.FilesChecked,
		FilesSkipped: p.res.FilesSkipped,
	})

	// 4a. Empty files -> direct OpPut.
	for _, sf := range emptyFiles {
		if ctx.Err() != nil {
			break
		}
		op := emptyFileOp(sf, ek.HashKey)
		if cerr := committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}, filesDone: 1}); cerr != nil {
			p.addErr(TransferError{Op: "commit", Path: sf.LogicalPath, Cause: cerr})
			break
		}
		p.stats.filesDone.Add(1)
	}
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
			p.addErr(TransferError{Op: "commit", Path: d, Cause: cerr})
			break
		}
	}

	sortScannedFiles(packFiles, opts.OrderBy)
	sortScannedFiles(standaloneFiles, opts.OrderBy)
	sortScannedFiles(chunkedFiles, opts.OrderBy)

	// 4b + 4c. Unified concurrent upload pool sharing one semaphore.
	largeWork := append(standaloneFiles, chunkedFiles...)
	sortScannedFiles(largeWork, opts.OrderBy)
	uploadSem := make(chan struct{}, workers)
	var laneWG sync.WaitGroup

	if len(packFiles) > 0 && ctx.Err() == nil && !opts.Budget.Tripped() {
		laneWG.Add(1)
		go func() {
			defer laneWG.Done()
			lane := packLane{uploader: bu, committer: committer, emit: emit, sem: uploadSem}
			for _, te := range lane.uploadGroup(ctx, packFiles) {
				p.addErr(te)
			}
		}()
	}

	if len(largeWork) > 0 && ctx.Err() == nil && !opts.Budget.Tripped() {
		p.runLargeLane(ctx, bu, committer, largeWork, workers, uploadSem)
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
		p.addErr(TransferError{Op: "commit-flush", Cause: ferr})
	}

	// 6. Deferred DeleteRemote barrier (only if ZERO upload/scan errors).
	finalErr := p.runDeleteBarrier(ctx, committer, deletePaths, deleteErr)

	evCount, _ := committer.stats()
	p.res.FilesBackedUp += committer.backedUp()
	p.res.FilesDone = int(p.stats.filesDone.Load())
	p.res.FilesFailed = int(p.stats.filesFailed.Load())
	p.res.BlobsUploaded = int(p.stats.blobsUploaded.Load())
	p.res.BlobsDeduped = int(p.stats.blobsDeduped.Load())
	p.res.BytesLogical = p.stats.bytesLogical.Load()
	p.res.BytesWire = p.stats.bytesWire.Load()
	p.res.BytesSavedDedup = p.stats.bytesSavedDedup.Load()
	p.res.EventsCommitted = evCount
	p.res.Duration = e.now().Sub(p.start)
	if opts.Budget.Tripped() {
		p.res.LimitReached = true
		p.res.FilesSkippedLimit = opts.Budget.SkippedOversize()
		if finalErr == nil && ctx.Err() == nil {
			finalErr = ErrMaxTransferReached
		}
	}

	emit(ProgressEvent{
		Time:         e.now(),
		Phase:        "done",
		BytesDone:    p.res.BytesLogical,
		BytesTotal:   bytesPlanned,
		BytesWire:    p.res.BytesWire,
		BytesDeduped: p.res.BytesSavedDedup,
		FilesDone:    p.res.FilesDone,
		FilesTotal:   p.res.FilesPlanned,
		ChecksDone:   p.res.FilesChecked,
		ChecksTotal:  p.res.FilesChecked,
		FilesSkipped: p.res.FilesSkipped,
		ErrorsCount:  len(p.res.Errors),
	})
	if finalErr != nil {
		return p.res, finalErr
	}
	if ctx.Err() != nil {
		return p.res, ctx.Err()
	}
	return p.res, nil
}

func (p *pushRun) runLargeLane(
	ctx context.Context,
	bu blobUploader,
	committer *batchCommitter,
	largeWork []ScannedFile,
	workers int,
	uploadSem chan struct{},
) {
	ch := make(chan ScannedFile, 1)
	var wg sync.WaitGroup
	standalone := standaloneLane{uploader: bu, committer: committer, emit: p.emit}
	chunked := chunkedLane{uploader: bu, committer: committer, emit: p.emit}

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
				if sf.Size >= p.eng.deps.PackOpts.ChunkSize {
					uerr = chunked.upload(ctx, sf)
				} else {
					uerr = standalone.upload(ctx, sf)
				}
				<-uploadSem
				if uerr != nil {
					p.stats.filesFailed.Add(1)
					p.addErr(TransferError{Op: "upload", Path: sf.LogicalPath, Cause: uerr})
					cl, cw := p.stats.liveTotals()
					p.emit(ProgressEvent{
						Time:         p.eng.now(),
						Phase:        "upload",
						LogicalPath:  sf.LogicalPath,
						BytesDone:    cl,
						BytesWire:    cw,
						BytesDeduped: p.stats.bytesSavedDedup.Load(),
						FilesDone:    int(p.stats.filesDone.Load()),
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
		if err := pauseIfNeeded(ctx, p.opts.PauseWait); err != nil {
			break dispatch
		}
		if p.opts.Budget.Tripped() {
			break dispatch
		}
		if p.opts.Budget != nil && p.opts.Budget.Mode() == CutoffCautious {
			resv, ok := p.opts.Budget.TryReserve(sf.Size)
			if !ok {
				p.opts.Budget.MarkSkippedOversize()
				p.eng.deps.Logger.Warn("skipping file exceeding remaining cautious --max-transfer budget", "path", sf.LogicalPath, "size", sf.Size)
				continue
			}
			resv.Release()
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
