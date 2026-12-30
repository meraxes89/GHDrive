package engine

import (
	"context"
	"fmt"
	"sync"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
)

type stagedPackFile struct {
	sf   ScannedFile
	hash [32]byte
	meta pack.EntryMeta
}

// packLane handles dense packing and pipelined upload of small (<16 MiB) files.
type packLane struct {
	uploader  blobUploader
	committer *batchCommitter
	emit      func(ProgressEvent)
	sem       chan struct{}
}

func (l packLane) uploadGroup(ctx context.Context, files []ScannedFile) []TransferError {
	if len(files) == 0 {
		return nil
	}
	u := l.uploader
	ek, err := u.deps.Keyring.Current()
	if err != nil {
		return []TransferError{{Op: "pack", Cause: err}}
	}
	verifyDedup := u.opts.VerifyDedup || !u.opts.syncFirst()

	packer, err := pack.NewPacker(ek.HashKey, u.deps.PackOpts)
	if err != nil {
		return []TransferError{{Op: "pack", Cause: err}}
	}
	defer packer.Close()

	workers := clampInt(u.opts.UploadWorkers, DefaultUploadWorkers, 1, 16)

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

		var relTag string
		var encSize int64
		var inlineBlobs []manifest.BlobRecord
		if rec, ok, derr := u.lookupLiveBlob(ctx, pr.BlobID, verifyDedup); derr == nil && ok {
			relTag = rec.ReleaseTag
			encSize = rec.EncSize
			u.stats.blobsDeduped.Add(1)
			u.stats.bytesSavedDedup.Add(pr.TotalLen)
		} else {
			plainR, oerr := pr.Open()
			if oerr != nil {
				return oerr
			}
			encBuf, _, eerr := u.encryptToTemp(pr.BlobID, plainR)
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
				u.stats.bytesInFlightLogical.Add(scaled - prevScaled)
				u.stats.bytesInFlightWire.Add(sent - prevSent)
				prevScaled = scaled
				prevSent = sent
			}
			clearInFlight := func() {
				if prevScaled != 0 {
					u.stats.bytesInFlightLogical.Add(-prevScaled)
					prevScaled = 0
				}
				if prevSent != 0 {
					u.stats.bytesInFlightWire.Add(-prevSent)
					prevSent = 0
				}
			}
			defer clearInFlight()

			curLog, curWire := u.stats.liveTotals()
			l.emit(ProgressEvent{
				Time:           u.now(),
				Phase:          "pack",
				LogicalPath:    packLabel,
				BlobID:         fmt.Sprintf("%x", pr.BlobID[:8]),
				BytesDone:      curLog,
				BytesWire:      curWire,
				BytesDeduped:   u.stats.bytesSavedDedup.Load(),
				FilesDone:      int(u.stats.filesDone.Load()),
				ItemID:         packItemID,
				ItemState:      "active",
				ItemBytesDone:  0,
				ItemBytesTotal: packLogical,
			})
			if l.sem != nil {
				select {
				case l.sem <- struct{}{}:
				case <-ctx.Done():
					_ = encBuf.Close()
					clearInFlight()
					return ctx.Err()
				}
			}
			out, perr := u.putEncryptedBlob(ctx, pr.BlobID, encBuf, func(sent, total int64) {
				var scaled int64
				if total > 0 {
					scaled = int64(float64(packLogical) * (float64(sent) / float64(total)))
				}
				if scaled > packLogical {
					scaled = packLogical
				}
				updateInFlight(scaled, sent)
				cl, cw := u.stats.liveTotals()
				l.emit(ProgressEvent{
					Time:           u.now(),
					Phase:          "pack",
					LogicalPath:    packLabel,
					BlobID:         fmt.Sprintf("%x", pr.BlobID[:8]),
					BytesDone:      cl,
					BytesWire:      cw,
					BytesDeduped:   u.stats.bytesSavedDedup.Load(),
					FilesDone:      int(u.stats.filesDone.Load()),
					ItemID:         packItemID,
					ItemState:      "active",
					ItemBytesDone:  scaled,
					ItemBytesTotal: packLogical,
				})
			})
			_ = encBuf.Close()
			if l.sem != nil {
				<-l.sem
			}
			if perr != nil {
				clearInFlight()
				cl, cw := u.stats.liveTotals()
				l.emit(ProgressEvent{
					Time:        u.now(),
					Phase:       "pack",
					LogicalPath: packLabel,
					BlobID:      fmt.Sprintf("%x", pr.BlobID[:8]),
					BytesDone:   cl,
					BytesWire:   cw,
					FilesDone:   int(u.stats.filesDone.Load()),
					ItemID:      packItemID,
					ItemState:   "error",
					Err:         perr.Error(),
				})
				return perr
			}
			clearInFlight()
			relTag = out.releaseTag
			encSize = out.encSize
			inlineBlobs = []manifest.BlobRecord{{
				BlobID:     pr.BlobID,
				ReleaseTag: relTag,
				EncSize:    encSize,
				PlainSize:  pr.TotalLen,
				Kind:       manifest.BlobPack,
				DeviceID:   u.deps.Config.DeviceID,
			}}
		}

		ops := make([]manifest.EventOp, 0, len(items))
		for i, pf := range items {
			var off, ln int64
			if len(pf.meta.Refs) > 0 {
				off = pf.meta.Refs[0].Offset
				ln = pf.meta.Refs[0].Length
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
				Refs:        []pack.BlobRef{{BlobID: pr.BlobID, Offset: off, Length: ln}},
			}
			if i == 0 && len(inlineBlobs) > 0 {
				op.InlineBlobs = inlineBlobs
			}
			ops = append(ops, op)
			u.stats.bytesLogical.Add(pf.sf.Size)
			u.stats.filesDone.Add(1)
		}

		unit := commitUnit{ops: ops, blobCount: 1, filesDone: len(items)}
		cl, cw := u.stats.liveTotals()
		l.emit(ProgressEvent{
			Time:           u.now(),
			Phase:          "pack",
			BlobID:         fmt.Sprintf("%x", pr.BlobID[:8]),
			BytesDone:      cl,
			BytesWire:      cw,
			BytesDeduped:   u.stats.bytesSavedDedup.Load(),
			FilesDone:      int(u.stats.filesDone.Load()),
			ItemID:         fmt.Sprintf("pack:%x", pr.BlobID[:8]),
			ItemState:      "done",
			ItemBytesDone:  packLogical,
			ItemBytesTotal: packLogical,
		})
		return l.committer.add(ctx, unit)
	}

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
				tb, sum, updated, serr := u.stageFileAndHash(f, ek.HashKey)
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
			u.stats.filesFailed.Add(1)
			addErr(TransferError{Op: "stage", Path: st.sf.LogicalPath, Cause: st.err})
			continue
		}
		tb, sum, updated := st.tb, st.sum, st.updated

		if existing, ok, derr := u.deps.Manifest.Index.Entries().LookupLiveEntryByHash(sum); derr == nil && ok && existing.Size == updated.Size {
			_ = tb.Close()
			if verifyDedup {
				allOK := true
				for _, r := range existing.Refs {
					if _, lok, lerr := u.lookupLiveBlob(ctx, r.BlobID, true); lerr != nil || !lok {
						allOK = false
						break
					}
				}
				if !allOK {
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
			u.stats.blobsDeduped.Add(1)
			u.stats.bytesSavedDedup.Add(updated.Size)
			u.stats.bytesLogical.Add(updated.Size)
			u.stats.filesDone.Add(1)
			if cerr := l.committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}, filesDone: 1}); cerr != nil {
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
		if tb.closed {
			var serr error
			tb, sum, updated, serr = u.stageFileAndHash(st.sf, ek.HashKey)
			if serr != nil {
				u.stats.filesFailed.Add(1)
				addErr(TransferError{Op: "stage", Path: st.sf.LogicalPath, Cause: serr})
				continue
			}
		}

		if len(pending) > 0 && (packer.DataLen()+updated.Size > u.deps.PackOpts.PackSize || pendingMetaEst > maxPackMetaBytes) {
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
			u.stats.filesFailed.Add(1)
			addErr(TransferError{Op: "pack-read", Path: updated.LogicalPath, Cause: rerr})
			continue
		}
		meta, _, aerr := packer.Add(updated.LogicalPath, updated.Size, rs)
		_ = tb.Close()
		if aerr != nil {
			u.stats.filesFailed.Add(1)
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
