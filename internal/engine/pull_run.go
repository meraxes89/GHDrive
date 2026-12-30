package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
)

// pullRun isolates all ephemeral per-invocation state for Engine.Pull.
type pullRun struct {
	eng   *Engine
	opts  PullOptions
	emit  func(ProgressEvent)
	start time.Time
	res   TransferResult
}

func (p *pullRun) execute(ctx context.Context) (TransferResult, error) {
	e := p.eng
	opts := p.opts
	emit := p.emit

	if opts.LocalRoot == "" {
		return p.res, fmt.Errorf("%w: empty LocalRoot", ErrInvalidConfig)
	}
	if opts.syncFirst() {
		emit(ProgressEvent{Time: e.now(), Phase: "sync"})
		sr, err := e.deps.Manifest.SyncPull(ctx)
		if err != nil {
			return p.res, err
		}
		p.res.Warnings = append(p.res.Warnings, sr.Warnings...)
	}

	// Pre-flight S5 tree conflict gate.
	conflicts, err := e.deps.Manifest.Index.Entries().ValidateTreeConflicts()
	if err != nil {
		return p.res, err
	}
	if len(conflicts) > 0 {
		return p.res, fmt.Errorf("%w: %d conflict(s) detected (first: %s)", ErrTreeConflict, len(conflicts), conflicts[0].FilePath)
	}

	rootAbs, err := filepath.Abs(opts.LocalRoot)
	if err != nil {
		return p.res, err
	}
	if !opts.DryRun {
		if err := os.MkdirAll(rootAbs, 0o755); err != nil {
			return p.res, err
		}
	}

	prefix := normalizeRemotePrefix(opts.RemotePrefix)
	filter, err := resolveFilter(opts.Filters, opts.FilterConfig, p.start)
	if err != nil {
		return p.res, err
	}
	all, err := e.deps.Manifest.Index.Entries().ListAll(false)
	if err != nil {
		return p.res, err
	}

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
			if parent == prefix || (prefix == "" && parent == "") {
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
			return p.res, fmt.Errorf("%w: %s", ErrSymlinkEscape, rel)
		}
		targets = append(targets, pullTarget{
			Entry:     ent,
			LocalPath: filepath.Join(rootAbs, filepath.FromSlash(rel)),
			RelPath:   rel,
		})
	}
	p.res.FilesScanned = len(targets)

	if err := verifyNoCaseCollision(targets); err != nil {
		return p.res, err
	}

	if !opts.DryRun {
		root, err := os.OpenRoot(rootAbs)
		if err != nil {
			return p.res, err
		}
		for _, t := range targets {
			if err := checkContainment(root, t.RelPath); err != nil {
				_ = root.Close()
				return p.res, err
			}
		}
		_ = root.Close()
	}

	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return p.res, err
	}

	effectiveWindow := opts.MtimeTolerance
	if !opts.DryRun && !opts.SizeOnly && !opts.ChecksumVerify && !opts.MtimeToleranceSet {
		if probed, perr := probeModifyWindow(rootAbs); perr != nil {
			e.deps.Logger.Debug("mtime modify-window probe failed; falling back to 0", "root", rootAbs, "err", perr)
		} else {
			effectiveWindow = probed
		}
	}
	p.res.EffectiveMtimeWindow = effectiveWindow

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
	p.res.FilesChecked = len(checkItems)

	var needed []pullTarget
	for i, t := range targets {
		out := pullOutcomes[i]
		p.res.BytesHashed += out.BytesHashed
		if out.MtimeHealed {
			p.res.MtimesHealed++
		}
		switch out.Decision {
		case DecisionError:
			p.res.Errors = append(p.res.Errors, TransferError{Op: "diff", Path: t.Entry.Path, Cause: out.Err})
		case DecisionSkipFast:
			p.res.FilesSkipped++
			p.res.FilesSkippedFast++
		case DecisionSkipHash:
			p.res.FilesSkipped++
			p.res.FilesSkippedHash++
		case DecisionSkipConflict:
			p.res.FilesSkipped++
		case DecisionTransfer:
			needed = append(needed, t)
		}
	}
	p.res.FilesPlanned = len(needed)

	plan, err := buildPullPlan(needed, e.deps.Manifest.Index, crypto.DefaultFrameSize, e.deps.Store.Capabilities().SupportsRange, opts)
	if err != nil {
		return p.res, err
	}
	sortBlobPlans(plan.BlobPlans, opts.OrderBy)
	sortPullTargets(plan.ChunkedFiles, opts.OrderBy)
	for _, bp := range plan.BlobPlans {
		if bp.Warning != "" {
			p.res.Warnings = append(p.res.Warnings, bp.Warning)
		}
	}

	if opts.DryRun {
		p.res.Duration = e.now().Sub(p.start)
		return p.res, nil
	}

	run, err := NewRunTempDir(e.tmp, DefaultMaxStagingDisk)
	if err != nil {
		return p.res, err
	}
	defer run.Close()

	var stats downloadStats
	var warnMtime atomic.Bool
	var errsMu sync.Mutex
	addErr := func(te TransferError) {
		errsMu.Lock()
		p.res.Errors = append(p.res.Errors, te)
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
		FilesTotal:   p.res.FilesPlanned,
		ChecksDone:   p.res.FilesChecked,
		ChecksTotal:  p.res.FilesChecked,
		FilesSkipped: p.res.FilesSkipped,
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
		p.res.Warnings = append(p.res.Warnings, "destination filesystem truncated file mtime precision; consider --mtime-tolerance or --size-only on future pushes")
	}

	p.res.FilesDone = int(stats.filesDone.Load())
	p.res.FilesFailed = int(stats.filesFailed.Load())
	p.res.BlobsDownloaded = int(stats.blobsDownloaded.Load())
	p.res.RangeRequests = int(stats.rangeRequests.Load())
	p.res.RangeFallbacks = int(stats.rangeFallbacks.Load())
	p.res.ReplicaFailover = int(stats.replicaFailover.Load())
	p.res.PartChunksResumed = int(stats.partChunksResumed.Load())
	p.res.BytesLogical = stats.bytesLogical.Load()
	p.res.BytesWire = stats.bytesWire.Load()
	p.res.Duration = e.now().Sub(p.start)
	if opts.Budget.Tripped() {
		p.res.LimitReached = true
		p.res.FilesSkippedLimit = opts.Budget.SkippedOversize()
	}

	emit(ProgressEvent{
		Time:         e.now(),
		Phase:        "done",
		BytesDone:    p.res.BytesLogical,
		BytesTotal:   bytesPlanned,
		BytesWire:    p.res.BytesWire,
		FilesDone:    p.res.FilesDone,
		FilesTotal:   p.res.FilesPlanned,
		ChecksDone:   p.res.FilesChecked,
		ChecksTotal:  p.res.FilesChecked,
		FilesSkipped: p.res.FilesSkipped,
		ErrorsCount:  len(p.res.Errors),
	})
	if opts.Budget.Tripped() && ctx.Err() == nil {
		return p.res, ErrMaxTransferReached
	}
	if ctx.Err() != nil {
		return p.res, ctx.Err()
	}
	return p.res, nil
}
