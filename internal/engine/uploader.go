package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
	"github.com/zeebo/blake3"
)

type uploadStats struct {
	blobsUploaded        atomic.Int64
	blobsDeduped         atomic.Int64
	bytesLogical         atomic.Int64
	bytesWire            atomic.Int64
	bytesInFlightLogical atomic.Int64
	bytesInFlightWire    atomic.Int64
	bytesSavedDedup      atomic.Int64
	filesDone            atomic.Int64
	filesFailed          atomic.Int64
}

func (s *uploadStats) liveTotals() (logical, wire int64) {
	return s.bytesLogical.Load() + s.bytesInFlightLogical.Load(),
		s.bytesWire.Load() + s.bytesInFlightWire.Load()
}

type uploadOutcome struct {
	releaseTag string
	encSize    int64
	deduped    bool
}

type stagedPackFile struct {
	sf   ScannedFile
	hash [32]byte
	meta pack.EntryMeta
}

// encryptToTemp encrypts plainReader into a bounded TempBuffer using S2 XChaCha20-Poly1305.
func (e *Engine) encryptToTemp(run *RunTempDir, ramLimit int64, blobID [32]byte, plain io.Reader) (*TempBuffer, int64, error) {
	buf := NewTempBuffer(run, ramLimit)
	ew, err := crypto.NewEncryptWriter(buf, e.deps.Keyring, crypto.EncryptOptions{
		Purpose:   crypto.PurposeData,
		ContextID: blobID,
	})
	if err != nil {
		_ = buf.Close()
		return nil, 0, err
	}
	if _, err := io.Copy(ew, plain); err != nil {
		_ = ew.Close()
		_ = buf.Close()
		return nil, 0, err
	}
	if err := ew.Close(); err != nil {
		_ = buf.Close()
		return nil, 0, err
	}
	return buf, buf.Size(), nil
}

// lookupLiveBlob checks S5 for a BlobGCLive location for blobID (S6 Contract #1).
// When verifyHead is true (e.g. !SyncFirst or VerifyDedup), confirms via store.Head.
func (e *Engine) lookupLiveBlob(ctx context.Context, blobID [32]byte, verifyHead bool) (manifest.BlobRecord, bool, error) {
	rec, ok, err := e.deps.Manifest.Index.Entries().LookupLiveBlobLocation(blobID)
	if err != nil || !ok {
		return manifest.BlobRecord{}, false, err
	}
	if !verifyHead {
		return rec, true, nil
	}
	assetName := volume.FormatDataAssetName(blobID)
	info, herr := e.deps.Store.Head(ctx, rec.ReleaseTag, assetName)
	if herr != nil {
		if errors.Is(herr, storage.ErrNotFound) {
			return manifest.BlobRecord{}, false, nil
		}
		return manifest.BlobRecord{}, false, herr
	}
	if rec.EncSize > 0 && info.Size != rec.EncSize {
		return manifest.BlobRecord{}, false, nil
	}
	return rec, true, nil
}

// progressReadSeeker wraps an io.ReadSeeker and emits throttled byte-offset
// updates as bytes are streamed to the remote store.
type progressReadSeeker struct {
	rs       io.ReadSeeker
	total    int64
	sent     int64
	lastEmit time.Time
	onTick   func(sent, total int64)
}

func (p *progressReadSeeker) Read(b []byte) (int, error) {
	n, err := p.rs.Read(b)
	if n > 0 {
		p.sent += int64(n)
		if p.onTick != nil {
			now := time.Now()
			if err == io.EOF || p.sent >= p.total || now.Sub(p.lastEmit) >= 150*time.Millisecond {
				p.lastEmit = now
				p.onTick(p.sent, p.total)
			}
		}
	}
	return n, err
}

func (p *progressReadSeeker) Seek(offset int64, whence int) (int64, error) {
	pos, err := p.rs.Seek(offset, whence)
	if err == nil {
		p.sent = pos
	}
	return pos, err
}

// putEncryptedBlob uploads encBuf to S6 Allocator + S3 BlobStore with strict
// Slot.Release and AlreadyExists size verification.
func (e *Engine) putEncryptedBlob(ctx context.Context, blobID [32]byte, encBuf *TempBuffer, stats *uploadStats, onTick ...func(sent, total int64)) (uploadOutcome, error) {
	assetName := volume.FormatDataAssetName(blobID)
	encSize := encBuf.Size()
	var tick func(sent, total int64)
	if len(onTick) > 0 {
		tick = onTick[0]
	}

	const maxVolRetries = 4
	for attempt := 0; attempt <= maxVolRetries; attempt++ {
		slot, err := e.deps.Alloc.Reserve(ctx)
		if err != nil {
			return uploadOutcome{}, err
		}
		rs, rerr := encBuf.Reader()
		if rerr != nil {
			slot.Release(volume.OutcomeFailed)
			return uploadOutcome{}, rerr
		}
		var body io.ReadSeeker = rs
		if tick != nil {
			body = &progressReadSeeker{rs: rs, total: encSize, onTick: tick}
		}

		_, perr := e.deps.Store.Put(ctx, slot.VolumeTag, assetName, body, storage.PutOptions{
			Size:        encSize,
			ContentType: "application/octet-stream",
		})
		if perr == nil {
			slot.Release(volume.OutcomeCommitted)
			stats.blobsUploaded.Add(1)
			stats.bytesWire.Add(encSize)
			return uploadOutcome{releaseTag: slot.VolumeTag, encSize: encSize}, nil
		}

		var ae *storage.AlreadyExistsError
		if errors.As(perr, &ae) || errors.Is(perr, storage.ErrAlreadyExists) {
			if ae != nil && ae.Existing.Size > 0 && ae.Existing.Size != encSize {
				slot.Release(volume.OutcomeFailed)
				return uploadOutcome{}, fmt.Errorf("%w: asset %s remote=%d local=%d", ErrBlobSizeMismatch, assetName, ae.Existing.Size, encSize)
			}
			// If Existing.Size wasn't populated, confirm via Head.
			if ae == nil || ae.Existing.Size <= 0 {
				info, herr := e.deps.Store.Head(ctx, slot.VolumeTag, assetName)
				if herr == nil && info.Size != encSize {
					slot.Release(volume.OutcomeFailed)
					return uploadOutcome{}, fmt.Errorf("%w: asset %s remote=%d local=%d", ErrBlobSizeMismatch, assetName, info.Size, encSize)
				}
			}
			slot.Release(volume.OutcomeAlreadyExists)
			stats.blobsDeduped.Add(1)
			stats.bytesSavedDedup.Add(encSize)
			return uploadOutcome{releaseTag: slot.VolumeTag, encSize: encSize, deduped: true}, nil
		}

		if errors.Is(perr, storage.ErrVolumeFull) {
			slot.Release(volume.OutcomeFailed)
			e.deps.Alloc.MarkVolumeFull(slot.VolumeTag)
			if attempt == maxVolRetries {
				return uploadOutcome{}, perr
			}
			continue
		}

		if errors.Is(perr, context.Canceled) || errors.Is(perr, context.DeadlineExceeded) {
			slot.Release(volume.OutcomeAmbiguous)
			return uploadOutcome{}, perr
		}

		// Distinguish likely ambiguous transport failures from definite 4xx.
		if errors.Is(perr, storage.ErrRateLimited) || errors.Is(perr, storage.ErrUploadInProgress) {
			slot.Release(volume.OutcomeAmbiguous)
		} else {
			slot.Release(volume.OutcomeFailed)
		}
		return uploadOutcome{}, perr
	}
	return uploadOutcome{}, storage.ErrVolumeFull
}

var stageCopyPool = sync.Pool{
	New: func() any {
		b := make([]byte, 128*1024)
		return &b
	},
}

// stageFileAndHash reads localPath into a bounded TempBuffer, checks open-FD
// mutation (before/after stat), and returns its keyed BLAKE3-256 hash.
func (e *Engine) stageFileAndHash(run *RunTempDir, ramLimit int64, sf ScannedFile, hashKey [32]byte) (*TempBuffer, [32]byte, ScannedFile, error) {
	f, err := os.Open(sf.LocalPath)
	if err != nil {
		return nil, [32]byte{}, sf, err
	}
	defer f.Close()

	before, err := f.Stat()
	if err != nil {
		return nil, [32]byte{}, sf, err
	}
	buf := NewTempBuffer(run, ramLimit)
	h, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		_ = buf.Close()
		return nil, [32]byte{}, sf, err
	}
	cpPtr := stageCopyPool.Get().(*[]byte)
	_, cErr := io.CopyBuffer(io.MultiWriter(buf, h), f, *cpPtr)
	stageCopyPool.Put(cpPtr)
	if cErr != nil {
		_ = buf.Close()
		return nil, [32]byte{}, sf, cErr
	}
	after, err := f.Stat()
	if err != nil {
		_ = buf.Close()
		return nil, [32]byte{}, sf, err
	}
	if fileMutated(before, after) {
		_ = buf.Close()
		return nil, [32]byte{}, sf, fmt.Errorf("%w: %s", ErrSourceMutated, sf.LocalPath)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	updated := sf
	updated.Size = after.Size()
	updated.Mode = uint32(after.Mode().Perm())
	updated.ModTimeNS = after.ModTime().UnixNano()
	return buf, sum, updated, nil
}

// uploadPackGroup packs pre-staged small files into one or more 64 MiB pack blobs,
// applying cross-pack file-level dedup and live-only blob dedup.
func (e *Engine) uploadPackGroup(
	ctx context.Context,
	run *RunTempDir,
	files []ScannedFile,
	committer *batchCommitter,
	stats *uploadStats,
	opts PushOptions,
	emit func(ProgressEvent),
	uploadSem ...chan struct{},
) []TransferError {
	var sem chan struct{}
	if len(uploadSem) > 0 {
		sem = uploadSem[0]
	}
	if len(files) == 0 {
		return nil
	}
	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return []TransferError{{Op: "pack", Cause: err}}
	}
	verifyDedup := opts.VerifyDedup || !opts.syncFirst()

	packer, err := pack.NewPacker(ek.HashKey, e.deps.PackOpts)
	if err != nil {
		return []TransferError{{Op: "pack", Cause: err}}
	}
	defer packer.Close()

	workers := clampInt(opts.UploadWorkers, DefaultUploadWorkers, 1, 16)

	type packJob struct {
		pr      *pack.PackResult
		pending []stagedPackFile
	}

	var (
		pending        []stagedPackFile
		errs           []TransferError
		errsMu         sync.Mutex
		pendingMetaEst int64
	)
	addErr := func(te TransferError) {
		errsMu.Lock()
		errs = append(errs, te)
		errsMu.Unlock()
	}

	processPack := func(job packJob) error {
		pr := job.pr
		items := job.pending
		defer pr.Close()

		var packLogical int64
		for _, pf := range items {
			packLogical += pf.sf.Size
		}

		// Live-only dedup check on the pack blob itself.
		var relTag string
		var encSize int64
		var inlineBlobs []manifest.BlobRecord
		if rec, ok, derr := e.lookupLiveBlob(ctx, pr.BlobID, verifyDedup); derr == nil && ok {
			relTag = rec.ReleaseTag
			encSize = rec.EncSize
			stats.blobsDeduped.Add(1)
			stats.bytesSavedDedup.Add(pr.TotalLen)
		} else {
			plainR, oerr := pr.Open()
			if oerr != nil {
				return oerr
			}
			encBuf, _, eerr := e.encryptToTemp(run, opts.MaxRAMBuffer, pr.BlobID, plainR)
			_ = plainR.Close()
			if eerr != nil {
				return eerr
			}
			packItemID := fmt.Sprintf("pack:%x", pr.BlobID[:8])
			packLabel := fmt.Sprintf("pack (%d files)", len(items))
			if len(items) == 1 {
				packLabel = items[0].sf.LogicalPath
			} else if len(items) > 1 {
				packLabel = fmt.Sprintf("%s (+%d in pack)", items[0].sf.LogicalPath, len(items)-1)
			}

			var prevScaled, prevSent int64
			updateInFlight := func(scaled, sent int64) {
				stats.bytesInFlightLogical.Add(scaled - prevScaled)
				stats.bytesInFlightWire.Add(sent - prevSent)
				prevScaled = scaled
				prevSent = sent
			}
			clearInFlight := func() {
				if prevScaled != 0 {
					stats.bytesInFlightLogical.Add(-prevScaled)
					prevScaled = 0
				}
				if prevSent != 0 {
					stats.bytesInFlightWire.Add(-prevSent)
					prevSent = 0
				}
			}
			defer clearInFlight()

			curLog, curWire := stats.liveTotals()
			emit(ProgressEvent{
				Time:           e.now(),
				Phase:          "pack",
				LogicalPath:    packLabel,
				BlobID:         fmt.Sprintf("%x", pr.BlobID[:8]),
				BytesDone:      curLog,
				BytesWire:      curWire,
				BytesDeduped:   stats.bytesSavedDedup.Load(),
				FilesDone:      int(stats.filesDone.Load()),
				ItemID:         packItemID,
				ItemState:      "active",
				ItemBytesDone:  0,
				ItemBytesTotal: packLogical,
			})
			if sem != nil {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					_ = encBuf.Close()
					clearInFlight()
					return ctx.Err()
				}
			}
			out, perr := e.putEncryptedBlob(ctx, pr.BlobID, encBuf, stats, func(sent, total int64) {
				var scaled int64
				if total > 0 {
					scaled = int64(float64(packLogical) * (float64(sent) / float64(total)))
				}
				if scaled > packLogical {
					scaled = packLogical
				}
				updateInFlight(scaled, sent)
				cl, cw := stats.liveTotals()
				emit(ProgressEvent{
					Time:           e.now(),
					Phase:          "pack",
					LogicalPath:    packLabel,
					BlobID:         fmt.Sprintf("%x", pr.BlobID[:8]),
					BytesDone:      cl,
					BytesWire:      cw,
					BytesDeduped:   stats.bytesSavedDedup.Load(),
					FilesDone:      int(stats.filesDone.Load()),
					ItemID:         packItemID,
					ItemState:      "active",
					ItemBytesDone:  scaled,
					ItemBytesTotal: packLogical,
				})
			})
			_ = encBuf.Close()
			if sem != nil {
				<-sem
			}
			if perr != nil {
				clearInFlight()
				cl, cw := stats.liveTotals()
				emit(ProgressEvent{
					Time:        e.now(),
					Phase:       "pack",
					LogicalPath: packLabel,
					BlobID:      fmt.Sprintf("%x", pr.BlobID[:8]),
					BytesDone:   cl,
					BytesWire:   cw,
					FilesDone:   int(stats.filesDone.Load()),
					ItemID:      packItemID,
					ItemState:   "error",
					Err:         perr.Error(),
				})
				return perr
			}
			// Clear in-flight before adding committed bytes so totals stay exact.
			clearInFlight()
			relTag = out.releaseTag
			encSize = out.encSize
			inlineBlobs = []manifest.BlobRecord{{
				BlobID:     pr.BlobID,
				ReleaseTag: relTag,
				EncSize:    encSize,
				PlainSize:  pr.TotalLen,
				Kind:       manifest.BlobPack,
				DeviceID:   e.deps.Config.DeviceID,
			}}
		}

		ops := make([]manifest.EventOp, 0, len(items))
		for i, pf := range items {
			var off, ln int64
			if len(pf.meta.Refs) > 0 {
				off = pf.meta.Refs[0].Offset
				ln = pf.meta.Refs[0].Length
			}
			ref := pack.BlobRef{
				BlobID: pr.BlobID,
				Offset: off,
				Length: ln,
			}
			op := manifest.EventOp{
				Kind:        manifest.OpPut,
				Path:        pf.sf.LogicalPath,
				EntryKind:   manifest.KindFile,
				Size:        pf.sf.Size,
				Mode:        pf.sf.Mode,
				ModTimeNS:   pf.sf.ModTimeNS,
				ContentHash: pf.hash,
				ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
				Refs:        []pack.BlobRef{ref},
			}
			if i == 0 && len(inlineBlobs) > 0 {
				op.InlineBlobs = inlineBlobs
			}
			ops = append(ops, op)
			stats.bytesLogical.Add(pf.sf.Size)
			stats.filesDone.Add(1)
		}

		unit := commitUnit{
			ops:       ops,
			blobCount: 1,
			filesDone: len(items),
		}
		cl, cw := stats.liveTotals()
		emit(ProgressEvent{
			Time:           e.now(),
			Phase:          "pack",
			BlobID:         fmt.Sprintf("%x", pr.BlobID[:8]),
			BytesDone:      cl,
			BytesWire:      cw,
			BytesDeduped:   stats.bytesSavedDedup.Load(),
			FilesDone:      int(stats.filesDone.Load()),
			ItemID:         fmt.Sprintf("pack:%x", pr.BlobID[:8]),
			ItemState:      "done",
			ItemBytesDone:  packLogical,
			ItemBytesTotal: packLogical,
		})
		return committer.add(ctx, unit)
	}

	// Pipelined bounded worker pool: 1 packer produces dense packs while up to
	// `workers` goroutines encrypt + upload concurrently with strict backpressure.
	jobCh := make(chan packJob, 1)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if perr := processPack(job); perr != nil {
					addErr(TransferError{Op: "pack-flush", Cause: perr})
				}
			}
		}()
	}

	flushCurrentPack := func() error {
		if len(pending) == 0 {
			return nil
		}
		pr, err := packer.Flush()
		if err != nil {
			return err
		}
		job := packJob{pr: pr, pending: pending}
		pending = nil
		pendingMetaEst = 0
		select {
		case jobCh <- job:
			return nil
		case <-ctx.Done():
			_ = pr.Close()
			return ctx.Err()
		}
	}

	const maxPackMetaBytes = 4 * 1024 * 1024

	// Bounded ordered pre-stage/hash pool: reads & BLAKE3-hashes files in parallel
	// while keeping packer.Add() strictly deterministic in input order.
	stageWorkers := clampInt(workers, 2, 1, 4)
	type stageOutcome struct {
		tb      *TempBuffer
		sum     [32]byte
		updated ScannedFile
		sf      ScannedFile
		err     error
	}
	stageCtx, cancelStage := context.WithCancel(ctx)
	defer cancelStage()
	stageResults := make(chan chan stageOutcome, stageWorkers*2)
	var stageWG sync.WaitGroup
	stageSem := make(chan struct{}, stageWorkers)
	stageWG.Add(1)
	go func() {
		defer stageWG.Done()
		defer close(stageResults)
		var innerWG sync.WaitGroup
		for _, sf := range files {
			if stageCtx.Err() != nil {
				break
			}
			resCh := make(chan stageOutcome, 1)
			select {
			case stageResults <- resCh:
			case <-stageCtx.Done():
				break
			}
			select {
			case stageSem <- struct{}{}:
			case <-stageCtx.Done():
				resCh <- stageOutcome{sf: sf, err: stageCtx.Err()}
				continue
			}
			innerWG.Add(1)
			go func(f ScannedFile, ch chan stageOutcome) {
				defer innerWG.Done()
				defer func() { <-stageSem }()
				tb, sum, updated, serr := e.stageFileAndHash(run, opts.MaxRAMBuffer, f, ek.HashKey)
				ch <- stageOutcome{tb: tb, sum: sum, updated: updated, sf: f, err: serr}
			}(sf, resCh)
		}
		innerWG.Wait()
	}()

	for resCh := range stageResults {
		st := <-resCh
		if ctx.Err() != nil {
			if st.tb != nil {
				_ = st.tb.Close()
			}
			addErr(TransferError{Op: "pack", Path: st.sf.LogicalPath, Cause: ctx.Err()})
			cancelStage()
			break
		}
		if st.err != nil {
			stats.filesFailed.Add(1)
			addErr(TransferError{Op: "stage", Path: st.sf.LogicalPath, Cause: st.err})
			continue
		}
		tb, sum, updated := st.tb, st.sum, st.updated

		// Cross-pack file-level dedup (only if all referenced blobs are BlobGCLive).
		if existing, ok, derr := e.deps.Manifest.Index.Entries().LookupLiveEntryByHash(sum); derr == nil && ok && existing.Size == updated.Size {
			_ = tb.Close()
			if verifyDedup {
				allOK := true
				for _, r := range existing.Refs {
					if _, lok, lerr := e.lookupLiveBlob(ctx, r.BlobID, true); lerr != nil || !lok {
						allOK = false
						break
					}
				}
				if !allOK {
					// Re-run without dedup by falling through.
					goto packAdd
				}
			}
			op := manifest.EventOp{
				Kind:        manifest.OpPut,
				Path:        updated.LogicalPath,
				EntryKind:   manifest.KindFile,
				Size:        updated.Size,
				Mode:        updated.Mode,
				ModTimeNS:   updated.ModTimeNS,
				ContentHash: sum,
				ChunkAlgo:   existing.ChunkAlgo,
				Refs:        existing.Refs,
			}
			stats.blobsDeduped.Add(1)
			stats.bytesSavedDedup.Add(updated.Size)
			stats.bytesLogical.Add(updated.Size)
			stats.filesDone.Add(1)
			if cerr := committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}, filesDone: 1}); cerr != nil {
				addErr(TransferError{Op: "commit", Path: updated.LogicalPath, Cause: cerr})
				cancelStage()
				for rem := range stageResults {
					if r, ok := <-rem; ok && r.tb != nil {
						_ = r.tb.Close()
					}
				}
				stageWG.Wait()
				close(jobCh)
				wg.Wait()
				return errs
			}
			continue
		}

	packAdd:
		// If tb was closed above during verifyDedup miss, re-stage.
		if tb.closed {
			var serr error
			tb, sum, updated, serr = e.stageFileAndHash(run, opts.MaxRAMBuffer, st.sf, ek.HashKey)
			if serr != nil {
				stats.filesFailed.Add(1)
				addErr(TransferError{Op: "stage", Path: st.sf.LogicalPath, Cause: serr})
				continue
			}
		}

		// Flush early if adding this file would exceed PackSize or meta budget.
		if len(pending) > 0 && (packer.DataLen()+updated.Size > e.deps.PackOpts.PackSize || pendingMetaEst > maxPackMetaBytes) {
			if ferr := flushCurrentPack(); ferr != nil {
				_ = tb.Close()
				addErr(TransferError{Op: "pack-flush", Cause: ferr})
				close(jobCh)
				wg.Wait()
				return errs
			}
		}

		rs, rerr := tb.Reader()
		if rerr != nil {
			_ = tb.Close()
			stats.filesFailed.Add(1)
			addErr(TransferError{Op: "pack-read", Path: updated.LogicalPath, Cause: rerr})
			continue
		}
		meta, _, aerr := packer.Add(updated.LogicalPath, updated.Size, rs)
		_ = tb.Close()
		if aerr != nil {
			stats.filesFailed.Add(1)
			addErr(TransferError{Op: "pack-add", Path: updated.LogicalPath, Cause: aerr})
			continue
		}
		pending = append(pending, stagedPackFile{sf: updated, hash: sum, meta: meta})
		pendingMetaEst += int64(180 + len(updated.LogicalPath))
	}

	if ferr := flushCurrentPack(); ferr != nil {
		addErr(TransferError{Op: "pack-flush", Cause: ferr})
	}
	cancelStage()
	// Drain any remaining pre-staged temp buffers so nothing leaks.
	for resCh := range stageResults {
		if st, ok := <-resCh; ok && st.tb != nil {
			_ = st.tb.Close()
		}
	}
	stageWG.Wait()
	close(jobCh)
	wg.Wait()
	return errs
}

// uploadStandalone uploads a 16-64 MiB file as a single standalone blob.
func (e *Engine) uploadStandalone(
	ctx context.Context,
	run *RunTempDir,
	sf ScannedFile,
	committer *batchCommitter,
	stats *uploadStats,
	opts PushOptions,
	emit func(ProgressEvent),
) error {
	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return err
	}
	verifyDedup := opts.VerifyDedup || !opts.syncFirst()

	tb, sum, updated, err := e.stageFileAndHash(run, opts.MaxRAMBuffer, sf, ek.HashKey)
	if err != nil {
		return err
	}
	defer tb.Close()

	var inlineBlobs []manifest.BlobRecord
	if _, ok, derr := e.lookupLiveBlob(ctx, sum, verifyDedup); derr == nil && ok {
		stats.blobsDeduped.Add(1)
		stats.bytesSavedDedup.Add(updated.Size)
	} else {
		rs, rerr := tb.Reader()
		if rerr != nil {
			return rerr
		}
		encBuf, encSize, eerr := e.encryptToTemp(run, opts.MaxRAMBuffer, sum, rs)
		if eerr != nil {
			return eerr
		}
		baseLogical := stats.bytesLogical.Load()
		baseWire := stats.bytesWire.Load()
		emit(ProgressEvent{
			Time:           e.now(),
			Phase:          "upload",
			LogicalPath:    updated.LogicalPath,
			BlobID:         fmt.Sprintf("%x", sum[:8]),
			BytesDone:      baseLogical,
			BytesWire:      baseWire,
			BytesDeduped:   stats.bytesSavedDedup.Load(),
			FilesDone:      int(stats.filesDone.Load()),
			ItemID:         updated.LogicalPath,
			ItemState:      "active",
			ItemBytesDone:  0,
			ItemBytesTotal: updated.Size,
		})
		out, perr := e.putEncryptedBlob(ctx, sum, encBuf, stats, func(sent, total int64) {
			var scaled int64
			if total > 0 {
				scaled = int64(float64(updated.Size) * (float64(sent) / float64(total)))
			}
			if scaled > updated.Size {
				scaled = updated.Size
			}
			emit(ProgressEvent{
				Time:           e.now(),
				Phase:          "upload",
				LogicalPath:    updated.LogicalPath,
				BlobID:         fmt.Sprintf("%x", sum[:8]),
				BytesDone:      baseLogical + scaled,
				BytesWire:      baseWire + sent,
				BytesDeduped:   stats.bytesSavedDedup.Load(),
				FilesDone:      int(stats.filesDone.Load()),
				ItemID:         updated.LogicalPath,
				ItemState:      "active",
				ItemBytesDone:  scaled,
				ItemBytesTotal: updated.Size,
			})
		})
		_ = encBuf.Close()
		if perr != nil {
			return perr
		}
		inlineBlobs = []manifest.BlobRecord{{
			BlobID:     sum,
			ReleaseTag: out.releaseTag,
			EncSize:    encSize,
			PlainSize:  updated.Size,
			Kind:       manifest.BlobStandalone,
			DeviceID:   e.deps.Config.DeviceID,
		}}
	}

	op := manifest.EventOp{
		Kind:        manifest.OpPut,
		Path:        updated.LogicalPath,
		EntryKind:   manifest.KindFile,
		Size:        updated.Size,
		Mode:        updated.Mode,
		ModTimeNS:   updated.ModTimeNS,
		ContentHash: sum,
		ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
		Refs:        []pack.BlobRef{{BlobID: sum, Offset: 0, Length: updated.Size}},
		InlineBlobs: inlineBlobs,
	}
	stats.bytesLogical.Add(updated.Size)
	stats.filesDone.Add(1)
	emit(ProgressEvent{
		Time:           e.now(),
		Phase:          "upload",
		LogicalPath:    updated.LogicalPath,
		BlobID:         fmt.Sprintf("%x", sum[:8]),
		BytesDone:      stats.bytesLogical.Load(),
		BytesWire:      stats.bytesWire.Load(),
		BytesDeduped:   stats.bytesSavedDedup.Load(),
		FilesDone:      int(stats.filesDone.Load()),
		ItemID:         updated.LogicalPath,
		ItemState:      "done",
		ItemBytesDone:  updated.Size,
		ItemBytesTotal: updated.Size,
	})
	return committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}, blobCount: 1, filesDone: 1})
}

// uploadChunked uploads a >=64 MiB file with resumable GHC1 ChunkCheckpoint
// tracking in transfer_queue and store.Head verification on resumed/aged chunks.
func (e *Engine) uploadChunked(
	ctx context.Context,
	run *RunTempDir,
	sf ScannedFile,
	committer *batchCommitter,
	stats *uploadStats,
	opts PushOptions,
	emit func(ProgressEvent),
) error {
	ek, err := e.deps.Keyring.Current()
	if err != nil {
		return err
	}
	verifyDedup := opts.VerifyDedup || !opts.syncFirst()
	agedTTL := opts.AgedChunkTTL
	if agedTTL <= 0 {
		agedTTL = DefaultAgedChunkTTL
	}

	f, err := os.Open(sf.LocalPath)
	if err != nil {
		return err
	}
	defer f.Close()

	before, err := f.Stat()
	if err != nil {
		return err
	}

	chunker, err := pack.NewChunker(ek.HashKey, e.deps.PackOpts)
	if err != nil {
		return err
	}
	plan, err := chunker.PlanSeekable(f, before.Size())
	if err != nil {
		return err
	}

	after, err := f.Stat()
	if err != nil {
		return err
	}
	if fileMutated(before, after) {
		return fmt.Errorf("%w: %s", ErrSourceMutated, sf.LocalPath)
	}
	updated := sf
	updated.Size = after.Size()
	updated.Mode = uint32(after.Mode().Perm())
	updated.ModTimeNS = after.ModTime().UnixNano()

	// Load existing upload checkpoint if compatible.
	resumedMap := make(map[uint32]ChunkRecord)
	if ti, ok, terr := e.deps.Manifest.Index.Transfers().Get("upload", updated.LogicalPath); terr == nil && ok {
		if ti.Size == updated.Size && ti.ModTimeNS == updated.ModTimeNS && ti.HasHash && ti.ContentHash == plan.ContentHash {
			if cp, derr := DecodeCheckpoint(ti.DoneChunksBlob); derr == nil && cp.ChunkSize == e.deps.PackOpts.ChunkSize {
				for _, cr := range cp.Chunks {
					if cr.State == ChunkStateUploaded || cr.State == ChunkStateDeduped {
						resumedMap[cr.Index] = cr
					}
				}
			}
		}
	}

	cp := ChunkCheckpoint{
		ContentHash: plan.ContentHash,
		TotalSize:   updated.Size,
		ChunkSize:   e.deps.PackOpts.ChunkSize,
		Chunks:      make([]ChunkRecord, len(plan.Chunks)),
	}
	var cpMu sync.Mutex
	saveCheckpoint := func(state string) {
		cpMu.Lock()
		raw, _ := EncodeCheckpoint(cp)
		cpMu.Unlock()
		_ = e.deps.Manifest.Index.Transfers().Upsert(manifest.TransferItem{
			Direction:      "upload",
			LocalPath:      updated.LocalPath,
			LogicalPath:    updated.LogicalPath,
			State:          state,
			Size:           updated.Size,
			ModTimeNS:      updated.ModTimeNS,
			ContentHash:    plan.ContentHash,
			HasHash:        true,
			ChunkSize:      e.deps.PackOpts.ChunkSize,
			DoneChunksBlob: raw,
			UpdatedAt:      e.now().Unix(),
		})
	}

	var inlineBlobs []manifest.BlobRecord
	var inlineMu sync.Mutex

	for i, ci := range plan.Chunks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		idx := uint32(i)

		// Check resumed chunk via store.Head (S6 Contract #2).
		if prev, ok := resumedMap[idx]; ok && prev.BlobID == ci.BlobID && prev.ReleaseTag != "" {
			assetName := volume.FormatDataAssetName(ci.BlobID)
			info, herr := e.deps.Store.Head(ctx, prev.ReleaseTag, assetName)
			if herr == nil && (prev.EncLen == 0 || info.Size == prev.EncLen) {
				cp.Chunks[i] = prev
				stats.blobsDeduped.Add(1)
				continue
			}
		}

		// Live-only dedup check (S6 Contract #1).
		if rec, ok, derr := e.lookupLiveBlob(ctx, ci.BlobID, verifyDedup); derr == nil && ok {
			cp.Chunks[i] = ChunkRecord{
				Index:      idx,
				BlobID:     ci.BlobID,
				Offset:     ci.Offset,
				PlainLen:   ci.Length,
				EncLen:     rec.EncSize,
				State:      ChunkStateDeduped,
				ReleaseTag: rec.ReleaseTag,
				UploadedAt: e.now().Unix(),
			}
			stats.blobsDeduped.Add(1)
			stats.bytesSavedDedup.Add(ci.Length)
			saveCheckpoint("uploading")
			continue
		}

		// Read chunk and encrypt into TempBuffer.
		section := io.NewSectionReader(f, ci.Offset, ci.Length)
		encBuf, encSize, eerr := e.encryptToTemp(run, opts.MaxRAMBuffer, ci.BlobID, section)
		if eerr != nil {
			return eerr
		}
		baseLogical := stats.bytesLogical.Load()
		baseWire := stats.bytesWire.Load()
		out, perr := e.putEncryptedBlob(ctx, ci.BlobID, encBuf, stats, func(sent, total int64) {
			var scaled int64
			if total > 0 {
				scaled = int64(float64(ci.Length) * (float64(sent) / float64(total)))
			}
			if scaled > ci.Length {
				scaled = ci.Length
			}
			emit(ProgressEvent{
				Time:           e.now(),
				Phase:          "upload",
				LogicalPath:    updated.LogicalPath,
				BlobID:         fmt.Sprintf("%x", ci.BlobID[:8]),
				BytesDone:      baseLogical + ci.Offset + scaled,
				BytesWire:      baseWire + sent,
				BytesDeduped:   stats.bytesSavedDedup.Load(),
				FilesDone:      int(stats.filesDone.Load()),
				ItemID:         updated.LogicalPath,
				ItemState:      "active",
				ItemBytesDone:  ci.Offset + scaled,
				ItemBytesTotal: updated.Size,
			})
		})
		_ = encBuf.Close()
		if perr != nil {
			return perr
		}

		cp.Chunks[i] = ChunkRecord{
			Index:      idx,
			BlobID:     ci.BlobID,
			Offset:     ci.Offset,
			PlainLen:   ci.Length,
			EncLen:     encSize,
			State:      ChunkStateUploaded,
			ReleaseTag: out.releaseTag,
			UploadedAt: e.now().Unix(),
		}
		inlineMu.Lock()
		inlineBlobs = append(inlineBlobs, manifest.BlobRecord{
			BlobID:     ci.BlobID,
			ReleaseTag: out.releaseTag,
			EncSize:    encSize,
			PlainSize:  ci.Length,
			Kind:       manifest.BlobChunk,
			DeviceID:   e.deps.Config.DeviceID,
		})
		inlineMu.Unlock()
		saveCheckpoint("uploading")

		emit(ProgressEvent{
			Time:           e.now(),
			Phase:          "upload",
			LogicalPath:    updated.LogicalPath,
			BlobID:         fmt.Sprintf("%x", ci.BlobID[:8]),
			BytesDone:      stats.bytesLogical.Load() + ci.Offset + ci.Length,
			BytesWire:      stats.bytesWire.Load(),
			BytesDeduped:   stats.bytesSavedDedup.Load(),
			FilesDone:      int(stats.filesDone.Load()),
			ItemID:         updated.LogicalPath,
			ItemState:      "active",
			ItemBytesDone:  ci.Offset + ci.Length,
			ItemBytesTotal: updated.Size,
		})
	}

	// Re-verify aged chunks (> AgedChunkTTL) via store.Head before committing OpPut.
	cutoff := e.now().Add(-agedTTL).Unix()
	for i, cr := range cp.Chunks {
		if cr.UploadedAt > 0 && cr.UploadedAt < cutoff {
			assetName := volume.FormatDataAssetName(cr.BlobID)
			info, herr := e.deps.Store.Head(ctx, cr.ReleaseTag, assetName)
			if herr != nil || (cr.EncLen > 0 && info.Size != cr.EncLen) {
				// Re-upload vanished aged chunk.
				section := io.NewSectionReader(f, cr.Offset, cr.PlainLen)
				encBuf, encSize, eerr := e.encryptToTemp(run, opts.MaxRAMBuffer, cr.BlobID, section)
				if eerr != nil {
					return eerr
				}
				out, perr := e.putEncryptedBlob(ctx, cr.BlobID, encBuf, stats)
				_ = encBuf.Close()
				if perr != nil {
					return perr
				}
				cp.Chunks[i].ReleaseTag = out.releaseTag
				cp.Chunks[i].EncLen = encSize
				cp.Chunks[i].UploadedAt = e.now().Unix()
				inlineBlobs = append(inlineBlobs, manifest.BlobRecord{
					BlobID:     cr.BlobID,
					ReleaseTag: out.releaseTag,
					EncSize:    encSize,
					PlainSize:  cr.PlainLen,
					Kind:       manifest.BlobChunk,
					DeviceID:   e.deps.Config.DeviceID,
				})
				saveCheckpoint("uploading")
			}
		}
	}

	// Verify open FD did not mutate across chunk reads.
	finalStat, err := f.Stat()
	if err != nil {
		return err
	}
	if fileMutated(before, finalStat) {
		return fmt.Errorf("%w: %s", ErrSourceMutated, sf.LocalPath)
	}

	refs := make([]pack.BlobRef, len(plan.Chunks))
	for i, ci := range plan.Chunks {
		refs[i] = pack.BlobRef{BlobID: ci.BlobID, Offset: 0, Length: ci.Length}
	}

	op := manifest.EventOp{
		Kind:        manifest.OpPut,
		Path:        updated.LogicalPath,
		EntryKind:   manifest.KindFile,
		Size:        updated.Size,
		Mode:        updated.Mode,
		ModTimeNS:   updated.ModTimeNS,
		ContentHash: plan.ContentHash,
		ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
		Refs:        refs,
		InlineBlobs: inlineBlobs,
	}
	stats.bytesLogical.Add(updated.Size)
	stats.filesDone.Add(1)
	return committer.add(ctx, commitUnit{
		ops:          []manifest.EventOp{op},
		blobCount:    len(inlineBlobs),
		queueDeletes: []string{updated.LogicalPath},
		filesDone:    1,
	})
}

func emptyFileOp(sf ScannedFile, hashKey [32]byte) manifest.EventOp {
	em := pack.EmptyEntry(sf.LogicalPath, hashKey)
	return manifest.EventOp{
		Kind:        manifest.OpPut,
		Path:        sf.LogicalPath,
		EntryKind:   manifest.KindFile,
		Size:        0,
		Mode:        sf.Mode,
		ModTimeNS:   sf.ModTimeNS,
		ContentHash: em.ContentHash,
		ChunkAlgo:   pack.ChunkAlgoFixed64MPack,
		Refs:        nil,
	}
}

// Unused helper guard for bytes import when needed.
var _ = bytes.NewReader
