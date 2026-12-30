package engine

import (
	"context"
	"fmt"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
)

// standaloneLane uploads 16-64 MiB files as single standalone blobs.
type standaloneLane struct {
	uploader  blobUploader
	committer *batchCommitter
	emit      func(ProgressEvent)
}

func (l standaloneLane) upload(ctx context.Context, sf ScannedFile) error {
	u := l.uploader
	ek, err := u.deps.Keyring.Current()
	if err != nil {
		return err
	}
	verifyDedup := u.opts.VerifyDedup || !u.opts.syncFirst()

	tb, sum, updated, err := u.stageFileAndHash(sf, ek.HashKey)
	if err != nil {
		return err
	}
	defer tb.Close()

	var inlineBlobs []manifest.BlobRecord
	if _, ok, derr := u.lookupLiveBlob(ctx, sum, verifyDedup); derr == nil && ok {
		u.stats.blobsDeduped.Add(1)
		u.stats.bytesSavedDedup.Add(updated.Size)
	} else {
		rs, rerr := tb.Reader()
		if rerr != nil {
			return rerr
		}
		encBuf, encSize, eerr := u.encryptToTemp(sum, rs)
		if eerr != nil {
			return eerr
		}
		baseLogical := u.stats.bytesLogical.Load()
		baseWire := u.stats.bytesWire.Load()
		l.emit(ProgressEvent{
			Time:           u.now(),
			Phase:          "upload",
			LogicalPath:    updated.LogicalPath,
			BlobID:         fmt.Sprintf("%x", sum[:8]),
			BytesDone:      baseLogical,
			BytesWire:      baseWire,
			BytesDeduped:   u.stats.bytesSavedDedup.Load(),
			FilesDone:      int(u.stats.filesDone.Load()),
			ItemID:         updated.LogicalPath,
			ItemState:      "active",
			ItemBytesDone:  0,
			ItemBytesTotal: updated.Size,
		})
		out, perr := u.putEncryptedBlob(ctx, sum, encBuf, func(sent, total int64) {
			var scaled int64
			if total > 0 {
				scaled = int64(float64(updated.Size) * (float64(sent) / float64(total)))
			}
			if scaled > updated.Size {
				scaled = updated.Size
			}
			l.emit(ProgressEvent{
				Time:           u.now(),
				Phase:          "upload",
				LogicalPath:    updated.LogicalPath,
				BlobID:         fmt.Sprintf("%x", sum[:8]),
				BytesDone:      baseLogical + scaled,
				BytesWire:      baseWire + sent,
				BytesDeduped:   u.stats.bytesSavedDedup.Load(),
				FilesDone:      int(u.stats.filesDone.Load()),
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
			DeviceID:   u.deps.Config.DeviceID,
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
	u.stats.bytesLogical.Add(updated.Size)
	u.stats.filesDone.Add(1)
	l.emit(ProgressEvent{
		Time:           u.now(),
		Phase:          "upload",
		LogicalPath:    updated.LogicalPath,
		BlobID:         fmt.Sprintf("%x", sum[:8]),
		BytesDone:      u.stats.bytesLogical.Load(),
		BytesWire:      u.stats.bytesWire.Load(),
		BytesDeduped:   u.stats.bytesSavedDedup.Load(),
		FilesDone:      int(u.stats.filesDone.Load()),
		ItemID:         updated.LogicalPath,
		ItemState:      "done",
		ItemBytesDone:  updated.Size,
		ItemBytesTotal: updated.Size,
	})
	return l.committer.add(ctx, commitUnit{ops: []manifest.EventOp{op}, blobCount: 1, filesDone: 1})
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
