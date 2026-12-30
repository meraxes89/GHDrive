package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/volume"
)

// chunkedLane uploads >=64 MiB files with resumable GHC1 ChunkCheckpoint
// tracking in transfer_queue and store.Head verification on resumed/aged chunks.
type chunkedLane struct {
	uploader  blobUploader
	committer *batchCommitter
	emit      func(ProgressEvent)
}

func (l chunkedLane) upload(ctx context.Context, sf ScannedFile) error {
	u := l.uploader
	ek, err := u.deps.Keyring.Current()
	if err != nil {
		return err
	}
	verifyDedup := u.opts.VerifyDedup || !u.opts.syncFirst()
	agedTTL := u.opts.AgedChunkTTL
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

	chunker, err := pack.NewChunker(ek.HashKey, u.deps.PackOpts)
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

	resumedMap := make(map[uint32]ChunkRecord)
	if ti, ok, terr := u.deps.Manifest.Index.Transfers().Get("upload", updated.LogicalPath); terr == nil && ok {
		if ti.Size == updated.Size && ti.ModTimeNS == updated.ModTimeNS && ti.HasHash && ti.ContentHash == plan.ContentHash {
			if cp, derr := DecodeCheckpoint(ti.DoneChunksBlob); derr == nil && cp.ChunkSize == u.deps.PackOpts.ChunkSize {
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
		ChunkSize:   u.deps.PackOpts.ChunkSize,
		Chunks:      make([]ChunkRecord, len(plan.Chunks)),
	}
	var cpMu sync.Mutex
	saveCheckpoint := func(state string) {
		cpMu.Lock()
		raw, _ := EncodeCheckpoint(cp)
		cpMu.Unlock()
		_ = u.deps.Manifest.Index.Transfers().Upsert(manifest.TransferItem{
			Direction:      "upload",
			LocalPath:      updated.LocalPath,
			LogicalPath:    updated.LogicalPath,
			State:          state,
			Size:           updated.Size,
			ModTimeNS:      updated.ModTimeNS,
			ContentHash:    plan.ContentHash,
			HasHash:        true,
			ChunkSize:      u.deps.PackOpts.ChunkSize,
			DoneChunksBlob: raw,
			UpdatedAt:      u.now().Unix(),
		})
	}

	var inlineBlobs []manifest.BlobRecord
	var inlineMu sync.Mutex

	for i, ci := range plan.Chunks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		idx := uint32(i)

		if prev, ok := resumedMap[idx]; ok && prev.BlobID == ci.BlobID && prev.ReleaseTag != "" {
			assetName := volume.FormatDataAssetName(ci.BlobID)
			info, herr := u.deps.Store.Head(ctx, prev.ReleaseTag, assetName)
			if herr == nil && (prev.EncLen == 0 || info.Size == prev.EncLen) {
				cp.Chunks[i] = prev
				u.stats.blobsDeduped.Add(1)
				continue
			}
		}

		if rec, ok, derr := u.lookupLiveBlob(ctx, ci.BlobID, verifyDedup); derr == nil && ok {
			cp.Chunks[i] = ChunkRecord{
				Index:      idx,
				BlobID:     ci.BlobID,
				Offset:     ci.Offset,
				PlainLen:   ci.Length,
				EncLen:     rec.EncSize,
				State:      ChunkStateDeduped,
				ReleaseTag: rec.ReleaseTag,
				UploadedAt: u.now().Unix(),
			}
			u.stats.blobsDeduped.Add(1)
			u.stats.bytesSavedDedup.Add(ci.Length)
			saveCheckpoint("uploading")
			continue
		}

		section := io.NewSectionReader(f, ci.Offset, ci.Length)
		encBuf, encSize, eerr := u.encryptToTemp(ci.BlobID, section)
		if eerr != nil {
			return eerr
		}
		baseLogical := u.stats.bytesLogical.Load()
		baseWire := u.stats.bytesWire.Load()
		out, perr := u.putEncryptedBlob(ctx, ci.BlobID, encBuf, func(sent, total int64) {
			var scaled int64
			if total > 0 {
				scaled = int64(float64(ci.Length) * (float64(sent) / float64(total)))
			}
			if scaled > ci.Length {
				scaled = ci.Length
			}
			l.emit(ProgressEvent{
				Time:           u.now(),
				Phase:          "upload",
				LogicalPath:    updated.LogicalPath,
				BlobID:         fmt.Sprintf("%x", ci.BlobID[:8]),
				BytesDone:      baseLogical + ci.Offset + scaled,
				BytesWire:      baseWire + sent,
				BytesDeduped:   u.stats.bytesSavedDedup.Load(),
				FilesDone:      int(u.stats.filesDone.Load()),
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
			UploadedAt: u.now().Unix(),
		}
		inlineMu.Lock()
		inlineBlobs = append(inlineBlobs, manifest.BlobRecord{
			BlobID:     ci.BlobID,
			ReleaseTag: out.releaseTag,
			EncSize:    encSize,
			PlainSize:  ci.Length,
			Kind:       manifest.BlobChunk,
			DeviceID:   u.deps.Config.DeviceID,
		})
		inlineMu.Unlock()
		saveCheckpoint("uploading")

		l.emit(ProgressEvent{
			Time:           u.now(),
			Phase:          "upload",
			LogicalPath:    updated.LogicalPath,
			BlobID:         fmt.Sprintf("%x", ci.BlobID[:8]),
			BytesDone:      u.stats.bytesLogical.Load() + ci.Offset + ci.Length,
			BytesWire:      u.stats.bytesWire.Load(),
			BytesDeduped:   u.stats.bytesSavedDedup.Load(),
			FilesDone:      int(u.stats.filesDone.Load()),
			ItemID:         updated.LogicalPath,
			ItemState:      "active",
			ItemBytesDone:  ci.Offset + ci.Length,
			ItemBytesTotal: updated.Size,
		})
	}

	cutoff := u.now().Add(-agedTTL).Unix()
	for i, cr := range cp.Chunks {
		if cr.UploadedAt > 0 && cr.UploadedAt < cutoff {
			assetName := volume.FormatDataAssetName(cr.BlobID)
			info, herr := u.deps.Store.Head(ctx, cr.ReleaseTag, assetName)
			if herr != nil || (cr.EncLen > 0 && info.Size != cr.EncLen) {
				section := io.NewSectionReader(f, cr.Offset, cr.PlainLen)
				encBuf, encSize, eerr := u.encryptToTemp(cr.BlobID, section)
				if eerr != nil {
					return eerr
				}
				out, perr := u.putEncryptedBlob(ctx, cr.BlobID, encBuf)
				_ = encBuf.Close()
				if perr != nil {
					return perr
				}
				cp.Chunks[i].ReleaseTag = out.releaseTag
				cp.Chunks[i].EncLen = encSize
				cp.Chunks[i].UploadedAt = u.now().Unix()
				inlineBlobs = append(inlineBlobs, manifest.BlobRecord{
					BlobID:     cr.BlobID,
					ReleaseTag: out.releaseTag,
					EncSize:    encSize,
					PlainSize:  cr.PlainLen,
					Kind:       manifest.BlobChunk,
					DeviceID:   u.deps.Config.DeviceID,
				})
				saveCheckpoint("uploading")
			}
		}
	}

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
	u.stats.bytesLogical.Add(updated.Size)
	u.stats.filesDone.Add(1)
	return l.committer.add(ctx, commitUnit{
		ops:          []manifest.EventOp{op},
		blobCount:    len(inlineBlobs),
		queueDeletes: []string{updated.LogicalPath},
		filesDone:    1,
	})
}
