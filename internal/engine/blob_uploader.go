package engine

import (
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

// blobUploader encapsulates staging, hashing, encryption, live-only dedup lookup,
// and S6-allocated upload shared across pack, standalone, and chunked lanes.
type blobUploader struct {
	deps  EngineDeps
	run   *RunTempDir
	stats *uploadStats
	opts  PushOptions
	now   func() time.Time
}

func (u blobUploader) encryptToTemp(blobID [32]byte, plain io.Reader) (*TempBuffer, int64, error) {
	buf := NewTempBuffer(u.run, u.opts.MaxRAMBuffer)
	ew, err := crypto.NewEncryptWriter(buf, u.deps.Keyring, crypto.EncryptOptions{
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

func (u blobUploader) lookupLiveBlob(ctx context.Context, blobID [32]byte, verifyHead bool) (manifest.BlobRecord, bool, error) {
	rec, ok, err := u.deps.Manifest.Index.Entries().LookupLiveBlobLocation(blobID)
	if err != nil || !ok {
		return manifest.BlobRecord{}, false, err
	}
	if !verifyHead {
		return rec, true, nil
	}
	assetName := volume.FormatDataAssetName(blobID)
	info, herr := u.deps.Store.Head(ctx, rec.ReleaseTag, assetName)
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

func (u blobUploader) putEncryptedBlob(ctx context.Context, blobID [32]byte, encBuf *TempBuffer, onTick ...func(sent, total int64)) (uploadOutcome, error) {
	assetName := volume.FormatDataAssetName(blobID)
	encSize := encBuf.Size()
	var tick func(sent, total int64)
	if len(onTick) > 0 {
		tick = onTick[0]
	}

	const maxVolRetries = 4
	for attempt := 0; attempt <= maxVolRetries; attempt++ {
		slot, err := u.deps.Alloc.Reserve(ctx)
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

		_, perr := u.deps.Store.Put(ctx, slot.VolumeTag, assetName, body, storage.PutOptions{
			Size:        encSize,
			ContentType: "application/octet-stream",
		})
		if perr == nil {
			slot.Release(volume.OutcomeCommitted)
			u.stats.blobsUploaded.Add(1)
			u.stats.bytesWire.Add(encSize)
			return uploadOutcome{releaseTag: slot.VolumeTag, encSize: encSize}, nil
		}

		var ae *storage.AlreadyExistsError
		if errors.As(perr, &ae) || errors.Is(perr, storage.ErrAlreadyExists) {
			if ae != nil && ae.Existing.Size > 0 && ae.Existing.Size != encSize {
				slot.Release(volume.OutcomeFailed)
				return uploadOutcome{}, fmt.Errorf("%w: asset %s remote=%d local=%d", ErrBlobSizeMismatch, assetName, ae.Existing.Size, encSize)
			}
			if ae == nil || ae.Existing.Size <= 0 {
				info, herr := u.deps.Store.Head(ctx, slot.VolumeTag, assetName)
				if herr == nil && info.Size != encSize {
					slot.Release(volume.OutcomeFailed)
					return uploadOutcome{}, fmt.Errorf("%w: asset %s remote=%d local=%d", ErrBlobSizeMismatch, assetName, info.Size, encSize)
				}
			}
			slot.Release(volume.OutcomeAlreadyExists)
			u.stats.blobsDeduped.Add(1)
			u.stats.bytesSavedDedup.Add(encSize)
			return uploadOutcome{releaseTag: slot.VolumeTag, encSize: encSize, deduped: true}, nil
		}

		if errors.Is(perr, storage.ErrVolumeFull) {
			slot.Release(volume.OutcomeFailed)
			u.deps.Alloc.MarkVolumeFull(slot.VolumeTag)
			if attempt == maxVolRetries {
				return uploadOutcome{}, perr
			}
			continue
		}

		if errors.Is(perr, context.Canceled) || errors.Is(perr, context.DeadlineExceeded) {
			slot.Release(volume.OutcomeAmbiguous)
			return uploadOutcome{}, perr
		}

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

func (u blobUploader) stageFileAndHash(sf ScannedFile, hashKey [32]byte) (*TempBuffer, [32]byte, ScannedFile, error) {
	f, err := os.Open(sf.LocalPath)
	if err != nil {
		return nil, [32]byte{}, sf, err
	}
	defer f.Close()

	before, err := f.Stat()
	if err != nil {
		return nil, [32]byte{}, sf, err
	}
	buf := NewTempBuffer(u.run, u.opts.MaxRAMBuffer)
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
