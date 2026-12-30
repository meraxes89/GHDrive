package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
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

type downloadStats struct {
	blobsDownloaded   atomic.Int64
	rangeRequests     atomic.Int64
	rangeFallbacks    atomic.Int64
	replicaFailover   atomic.Int64
	bytesLogical      atomic.Int64
	bytesWire         atomic.Int64
	partChunksResumed atomic.Int64
	filesDone         atomic.Int64
	filesFailed       atomic.Int64
}

// sanitizeMode strips setuid/setgid/sticky bits and ensures owner +rw.
func sanitizeMode(mode uint32) os.FileMode {
	m := os.FileMode(mode) & 0o777
	if m == 0 {
		m = 0o644
	}
	return m | 0o600
}

// verifyNoCaseCollision detects logical paths that collide under lowercase folding.
func verifyNoCaseCollision(targets []pullTarget) error {
	seen := make(map[string]string, len(targets))
	for _, t := range targets {
		key := strings.ToLower(t.RelPath)
		if prev, exists := seen[key]; exists && prev != t.RelPath {
			return fmt.Errorf("%w: %q vs %q", ErrCaseCollision, prev, t.RelPath)
		}
		seen[key] = t.RelPath
	}
	return nil
}

// checkContainment opens rootAbs with os.Root and verifies relPath does not
// traverse outside rootAbs via symlinks or .. segments.
func checkContainment(root *os.Root, relPOSIX string) error {
	if relPOSIX == "" || strings.HasPrefix(relPOSIX, "/") {
		return fmt.Errorf("%w: %q", ErrSymlinkEscape, relPOSIX)
	}
	parts := strings.Split(relPOSIX, "/")
	cur := ""
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: %q", ErrSymlinkEscape, relPOSIX)
		}
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Doesn't exist yet; remaining parents will be created inside root.
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink at %q", ErrSymlinkEscape, cur)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("%w: non-directory parent %q", ErrTreeConflict, cur)
		}
	}
	return nil
}

func (e *Engine) writeVerifiedFile(dest string, entry manifest.FileEntry, src io.Reader, hashKey [32]byte, warnMtime *atomic.Bool) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".ghdrive-part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cerr := pack.CopyAndVerify(f, src, hashKey, entry.ContentHash, entry.Size)
	if cerr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: %s: %v", ErrCorruptData, entry.Path, cerr)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, sanitizeMode(entry.Mode)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if entry.ModTimeNS > 0 {
		mt := time.Unix(0, entry.ModTimeNS)
		_ = os.Chtimes(dest, mt, mt)
		if info, serr := os.Lstat(dest); serr == nil && mtimeTruncated(entry.ModTimeNS, info.ModTime()) {
			warnMtime.Store(true)
		}
	}
	return nil
}

// executeFullBlob fetches the entire encrypted blob once, decrypts sequentially,
// writes all requested entries in ascending offset order, and handles intra-pack
// dedup fan-out with bounded open FDs.
func (e *Engine) executeFullBlob(
	ctx context.Context,
	bp blobFetchPlan,
	run *RunTempDir,
	stats *downloadStats,
	hashKey [32]byte,
	warnMtime *atomic.Bool,
) error {
	assetName := volume.FormatDataAssetName(bp.BlobID)

	var lastErr error
	for ri, rep := range bp.Replicas {
		if ri > 0 {
			stats.replicaFailover.Add(1)
		}
		rc, info, gerr := e.deps.Store.Get(ctx, rep.ReleaseTag, assetName)
		if gerr != nil {
			lastErr = gerr
			continue
		}
		stats.blobsDownloaded.Add(1)
		stats.bytesWire.Add(info.Size)

		dr, derr := crypto.NewDecryptReader(rc, e.deps.Keyring, crypto.PurposeData, bp.BlobID)
		if derr != nil {
			_ = rc.Close()
			lastErr = fmt.Errorf("%w: %v", ErrCorruptData, derr)
			continue
		}

		// Group items by (offset, length) to handle intra-pack dedup fan-out cleanly.
		type spanKey struct{ off, len int64 }
		groups := make(map[spanKey][]packFetchItem)
		var keys []spanKey
		for _, it := range bp.Items {
			k := spanKey{it.Ref.Offset, it.Ref.Length}
			if _, ok := groups[k]; !ok {
				keys = append(keys, k)
			}
			groups[k] = append(groups[k], it)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].off < keys[j].off })

		var curPos int64
		var streamErr error
		for _, k := range keys {
			if k.off > curPos {
				if _, err := io.CopyN(io.Discard, dr, k.off-curPos); err != nil {
					streamErr = err
					break
				}
				curPos = k.off
			}
			grp := groups[k]
			primary := grp[0]
			if werr := e.writeVerifiedFile(primary.Target.LocalPath, primary.Target.Entry, io.LimitReader(dr, k.len), hashKey, warnMtime); werr != nil {
				streamErr = werr
				break
			}
			curPos += k.len
			stats.bytesLogical.Add(k.len)
			stats.filesDone.Add(1)

			// Fan out intra-pack duplicates by local copy from verified primary.
			for _, dup := range grp[1:] {
				if cerr := copyLocalVerified(primary.Target.LocalPath, dup.Target.LocalPath, dup.Target.Entry, warnMtime); cerr != nil {
					streamErr = cerr
					break
				}
				stats.bytesLogical.Add(k.len)
				stats.filesDone.Add(1)
			}
			if streamErr != nil {
				break
			}
		}
		_ = dr.Close()
		_ = rc.Close()

		if streamErr == nil {
			return nil
		}
		lastErr = streamErr
		if !errors.Is(streamErr, ErrCorruptData) {
			break
		}
	}
	return lastErr
}

func copyLocalVerified(srcPath, dstPath string, entry manifest.FileEntry, warnMtime *atomic.Bool) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dstPath + ".ghdrive-part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = out.Close()
	_ = os.Chmod(tmp, sanitizeMode(entry.Mode))
	if err := os.Rename(tmp, dstPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if entry.ModTimeNS > 0 {
		mt := time.Unix(0, entry.ModTimeNS)
		_ = os.Chtimes(dstPath, mt, mt)
		if info, serr := os.Lstat(dstPath); serr == nil && mtimeTruncated(entry.ModTimeNS, info.ModTime()) {
			warnMtime.Store(true)
		}
	}
	return nil
}

// executeRangeBlob downloads only the merged frame spans via HTTP Range, decrypts
// each frame with crypto.DecryptFrameAt, and verifies/writes each target file.
// Falls back once to executeFullBlob if the backend does not support Range.
func (e *Engine) executeRangeBlob(
	ctx context.Context,
	bp blobFetchPlan,
	run *RunTempDir,
	stats *downloadStats,
	hashKey [32]byte,
	opts PullOptions,
	warnMtime *atomic.Bool,
) error {
	assetName := volume.FormatDataAssetName(bp.BlobID)
	maxRetries := opts.MaxRangeRetries
	if maxRetries <= 0 {
		maxRetries = DefaultMaxRangeRetries
	}

	var lastErr error
	for ri, rep := range bp.Replicas {
		if ri > 0 {
			stats.replicaFailover.Add(1)
		}

		// Read the 112-byte encrypted header once to authenticate frames.
		hrc, _, herr := e.deps.Store.GetRange(ctx, rep.ReleaseTag, assetName, 0, crypto.HeaderSize-1)
		if herr != nil {
			if errors.Is(herr, storage.ErrRangeNotSupported) || errors.Is(herr, ErrRangeNotSupported) {
				stats.rangeFallbacks.Add(1)
				return e.executeFullBlob(ctx, bp, run, stats, hashKey, warnMtime)
			}
			lastErr = herr
			continue
		}
		hdrBytes, herr := io.ReadAll(io.LimitReader(hrc, crypto.HeaderSize))
		_ = hrc.Close()
		if herr != nil || len(hdrBytes) != crypto.HeaderSize {
			lastErr = fmt.Errorf("%w: short header read", ErrCorruptData)
			continue
		}
		hdr, herr := crypto.DecodeHeader(bytes.NewReader(hdrBytes))
		if herr != nil {
			lastErr = fmt.Errorf("%w: %v", ErrCorruptData, herr)
			continue
		}
		stats.rangeRequests.Add(1)
		stats.bytesWire.Add(int64(len(hdrBytes)))

		replicaFailed := false
		for _, sp := range bp.Spans {
			var spanData []byte
			var fetchErr error
			for attempt := 0; attempt <= maxRetries; attempt++ {
				rc, rinfo, gerr := e.deps.Store.GetRange(ctx, rep.ReleaseTag, assetName, sp.StartByte, sp.EndByte)
				if gerr != nil {
					if errors.Is(gerr, storage.ErrRangeNotSupported) {
						stats.rangeFallbacks.Add(1)
						return e.executeFullBlob(ctx, bp, run, stats, hashKey, warnMtime)
					}
					fetchErr = gerr
					continue
				}
				spanData, fetchErr = io.ReadAll(io.LimitReader(rc, rinfo.Length))
				_ = rc.Close()
				if fetchErr == nil && int64(len(spanData)) == rinfo.Length {
					stats.rangeRequests.Add(1)
					stats.bytesWire.Add(rinfo.Length)
					break
				}
			}
			if fetchErr != nil {
				lastErr = fetchErr
				replicaFailed = true
				break
			}

			// Decrypt frames sp.FirstFrm..sp.LastFrm sequentially into a plaintext slice.
			frameStride := crypto.EncFrameStride(hdr.FrameSize)
			var plain bytes.Buffer
			cursor := 0
			for fIdx := sp.FirstFrm; fIdx <= sp.LastFrm; fIdx++ {
				if cursor+crypto.FrameHeaderSize > len(spanData) {
					lastErr = fmt.Errorf("%w: truncated frame header %d", ErrCorruptData, fIdx)
					replicaFailed = true
					break
				}
				// Use frameStride or remaining bytes for the last partial frame.
				rem := len(spanData) - cursor
				encLen := int(frameStride)
				if fIdx == sp.LastFrm || rem < encLen {
					encLen = rem
				}
				pt, _, derr := crypto.DecryptFrameAt(hdr, e.deps.Keyring, crypto.PurposeData, bp.BlobID, fIdx, spanData[cursor:cursor+encLen], nil)
				if derr != nil {
					lastErr = fmt.Errorf("%w: frame %d: %v", ErrCorruptData, fIdx, derr)
					replicaFailed = true
					break
				}
				plain.Write(pt)
				cursor += encLen
			}
			if replicaFailed {
				break
			}

			spanPlainStart := int64(sp.FirstFrm) * int64(hdr.FrameSize)
			allPlain := plain.Bytes()
			for _, it := range sp.Items {
				relStart := int(it.Ref.Offset - spanPlainStart)
				relEnd := relStart + int(it.Ref.Length)
				if relStart < 0 || relEnd > len(allPlain) {
					lastErr = fmt.Errorf("%w: ref %s out of range", ErrCorruptData, it.Target.Entry.Path)
					replicaFailed = true
					break
				}
				if werr := e.writeVerifiedFile(it.Target.LocalPath, it.Target.Entry, bytes.NewReader(allPlain[relStart:relEnd]), hashKey, warnMtime); werr != nil {
					lastErr = werr
					replicaFailed = true
					break
				}
				stats.bytesLogical.Add(it.Ref.Length)
				stats.filesDone.Add(1)
			}
			if replicaFailed {
				break
			}
		}

		if !replicaFailed {
			return nil
		}
	}
	return lastErr
}

// executeChunked downloads a multi-chunk file into <dest>.ghdrive-part using
// WriteAt and resumes strictly when (content_hash, size, chunk_size, part_size, part_mtime_ns) match.
func (e *Engine) executeChunked(
	ctx context.Context,
	t pullTarget,
	stats *downloadStats,
	hashKey [32]byte,
	warnMtime *atomic.Bool,
	pauseWait func(context.Context) error,
) error {
	if err := os.MkdirAll(filepath.Dir(t.LocalPath), 0o755); err != nil {
		return err
	}
	partPath := t.LocalPath + ".ghdrive-part"
	chunkSize := e.deps.PackOpts.ChunkSize

	// Check download resume checkpoint.
	doneChunks := make(map[uint32]bool)
	reusePart := false
	if ti, ok, terr := e.deps.Manifest.Index.Transfers().Get("download", t.Entry.Path); terr == nil && ok {
		if ti.HasHash && ti.ContentHash == t.Entry.ContentHash &&
			ti.Size == t.Entry.Size && ti.ChunkSize == chunkSize &&
			ti.PartPath == partPath {
			if pinfo, perr := os.Lstat(partPath); perr == nil && pinfo.Size() == t.Entry.Size && pinfo.ModTime().UnixNano() == ti.PartModTimeNS {
				if cp, derr := DecodeCheckpoint(ti.DoneChunksBlob); derr == nil {
					reusePart = true
					for _, cr := range cp.Chunks {
						if cr.State == ChunkStateUploaded {
							doneChunks[cr.Index] = true
						}
					}
				}
			}
		}
	}

	// Cross-device stateless .ghdrive-part recovery when local SQLite has no row.
	recoveredPart := false
	if !reusePart && len(t.Entry.Refs) > 1 {
		rdone, _, ok, rerr := recoverPartChunks(ctx, partPath, t.Entry, hashKey, pauseWait)
		if rerr != nil {
			return rerr
		}
		if ok && len(rdone) > 0 {
			reusePart = true
			recoveredPart = true
			doneChunks = rdone
			stats.partChunksResumed.Add(int64(len(rdone)))
			e.deps.Logger.Info("recovered verified chunks from orphaned .ghdrive-part",
				"path", t.Entry.Path, "chunks", len(rdone), "total_chunks", len(t.Entry.Refs))
		}
	}

	flags := os.O_CREATE | os.O_RDWR
	if !reusePart {
		flags |= os.O_TRUNC
		_ = e.deps.Manifest.Index.Transfers().Delete("download", t.Entry.Path)
	}
	f, err := os.OpenFile(partPath, flags, 0o600)
	if err != nil {
		return err
	}
	if !reusePart || recoveredPart {
		if pinfo, serr := f.Stat(); serr != nil || pinfo.Size() != t.Entry.Size {
			if err := f.Truncate(t.Entry.Size); err != nil {
				_ = f.Close()
				_ = os.Remove(partPath)
				return err
			}
		}
	}

	cp := ChunkCheckpoint{
		ContentHash: t.Entry.ContentHash,
		TotalSize:   t.Entry.Size,
		ChunkSize:   chunkSize,
		Chunks:      make([]ChunkRecord, len(t.Entry.Refs)),
	}
	var fileOff int64
	var mu sync.Mutex

	saveCP := func() {
		pinfo, err := f.Stat()
		if err != nil {
			return
		}
		mu.Lock()
		raw, _ := EncodeCheckpoint(cp)
		mu.Unlock()
		_ = e.deps.Manifest.Index.Transfers().Upsert(manifest.TransferItem{
			Direction:      "download",
			LocalPath:      t.LocalPath,
			LogicalPath:    t.Entry.Path,
			State:          "downloading",
			Size:           t.Entry.Size,
			ModTimeNS:      t.Entry.ModTimeNS,
			ContentHash:    t.Entry.ContentHash,
			HasHash:        true,
			ChunkSize:      chunkSize,
			PartPath:       partPath,
			PartModTimeNS:  pinfo.ModTime().UnixNano(),
			DoneChunksBlob: raw,
			UpdatedAt:      e.now().Unix(),
		})
	}

	for i, ref := range t.Entry.Refs {
		idx := uint32(i)
		offset := fileOff
		fileOff += ref.Length
		cp.Chunks[i] = ChunkRecord{
			Index:    idx,
			BlobID:   ref.BlobID,
			Offset:   offset,
			PlainLen: ref.Length,
		}
		if doneChunks[idx] {
			cp.Chunks[i].State = ChunkStateUploaded
			continue
		}
		if err := pauseIfNeeded(ctx, pauseWait); err != nil {
			_ = f.Close()
			return err
		}

		if ctx.Err() != nil {
			_ = f.Close()
			return ctx.Err()
		}

		replicas, _, rerr := selectReplicas(e.deps.Manifest.Index, ref.BlobID)
		if rerr != nil {
			_ = f.Close()
			return rerr
		}
		assetName := volume.FormatDataAssetName(ref.BlobID)
		var chunkErr error
		for ri, rep := range replicas {
			if ri > 0 {
				stats.replicaFailover.Add(1)
			}
			rc, info, gerr := e.deps.Store.Get(ctx, rep.ReleaseTag, assetName)
			if gerr != nil {
				chunkErr = gerr
				continue
			}
			stats.blobsDownloaded.Add(1)
			stats.bytesWire.Add(info.Size)

			dr, derr := crypto.NewDecryptReader(rc, e.deps.Keyring, crypto.PurposeData, ref.BlobID)
			if derr != nil {
				_ = rc.Close()
				chunkErr = fmt.Errorf("%w: %v", ErrCorruptData, derr)
				continue
			}
			w := &offsetWriter{f: f, off: offset}
			verr := pack.CopyAndVerify(w, dr, hashKey, ref.BlobID, ref.Length)
			_ = dr.Close()
			_ = rc.Close()
			if verr == nil {
				chunkErr = nil
				cp.Chunks[i].State = ChunkStateUploaded
				cp.Chunks[i].ReleaseTag = rep.ReleaseTag
				stats.bytesLogical.Add(ref.Length)
				saveCP()
				break
			}
			chunkErr = fmt.Errorf("%w: chunk %d: %v", ErrCorruptData, i, verr)
		}
		if chunkErr != nil {
			_ = f.Close()
			return chunkErr
		}
	}

	// Verify full-file keyed BLAKE3 before atomic rename.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return err
	}
	h, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		_ = f.Close()
		return err
	}
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return err
	}
	var got [32]byte
	h.Sum(got[:0])
	if got != t.Entry.ContentHash {
		_ = f.Close()
		_ = os.Remove(partPath)
		_ = e.deps.Manifest.Index.Transfers().Delete("download", t.Entry.Path)
		return fmt.Errorf("%w: full-file hash mismatch for %s", ErrCorruptData, t.Entry.Path)
	}
	_ = f.Sync()
	_ = f.Close()
	_ = os.Chmod(partPath, sanitizeMode(t.Entry.Mode))
	if err := os.Rename(partPath, t.LocalPath); err != nil {
		return err
	}
	if t.Entry.ModTimeNS > 0 {
		mt := time.Unix(0, t.Entry.ModTimeNS)
		_ = os.Chtimes(t.LocalPath, mt, mt)
		if info, serr := os.Lstat(t.LocalPath); serr == nil && mtimeTruncated(t.Entry.ModTimeNS, info.ModTime()) {
			warnMtime.Store(true)
		}
	}
	_ = e.deps.Manifest.Index.Transfers().Delete("download", t.Entry.Path)
	stats.filesDone.Add(1)
	return nil
}

type offsetWriter struct {
	f   *os.File
	off int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

// Helper to suppress unused import warning if path is not directly used elsewhere.
var _ = path.Base
