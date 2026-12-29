package engine

import (
	"context"
	"io"
	"os"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/zeebo/blake3"
)

// recoverPartChunks inspects an orphaned <dest>.ghdrive-part regular file when
// local SQLite transfer_queue has no row (e.g. cross-device OTG resume).
//
// It verifies each complete chunk slice [off, off+ref.Length) locally via
// keyed BLAKE3-256 against ref.BlobID and returns the set of verified chunk
// indices plus their ChunkRecords. If 0 chunks verify or the file is invalid
// (symlink, empty, or larger than remote.Size), returns (nil, false, nil) so
// the caller cleanly truncates and restarts.
func recoverPartChunks(
	ctx context.Context,
	partPath string,
	entry manifest.FileEntry,
	hashKey [32]byte,
	pauseWait func(context.Context) error,
) (done map[uint32]bool, recs []ChunkRecord, ok bool, err error) {
	info, err := os.Lstat(partPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, false, nil
	}
	partSize := info.Size()
	if partSize <= 0 || partSize > entry.Size {
		return nil, nil, false, nil
	}

	f, err := os.Open(partPath)
	if err != nil {
		return nil, nil, false, err
	}
	defer f.Close()

	bufPtr := checkBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer checkBufPool.Put(bufPtr)

	done = make(map[uint32]bool)
	recs = make([]ChunkRecord, len(entry.Refs))
	var offset int64
	recovered := 0

	for i, ref := range entry.Refs {
		idx := uint32(i)
		recs[i] = ChunkRecord{
			Index:    idx,
			BlobID:   ref.BlobID,
			Offset:   offset,
			PlainLen: ref.Length,
		}
		chunkEnd := offset + ref.Length
		if chunkEnd > partSize {
			offset = chunkEnd
			continue
		}

		h, herr := blake3.NewKeyed(hashKey[:])
		if herr != nil {
			return nil, nil, false, herr
		}
		sr := io.NewSectionReader(f, offset, ref.Length)
		for {
			if perr := pauseIfNeeded(ctx, pauseWait); perr != nil {
				return nil, nil, false, perr
			}
			n, rerr := sr.Read(buf)
			if n > 0 {
				_, _ = h.Write(buf[:n])
			}
			if rerr != nil {
				if rerr == io.EOF {
					break
				}
				return nil, nil, false, rerr
			}
		}
		var sum [32]byte
		h.Sum(sum[:0])
		if sum == ref.BlobID {
			done[idx] = true
			recs[i].State = ChunkStateUploaded
			recovered++
		}
		offset = chunkEnd
	}

	if recovered == 0 {
		return nil, nil, false, nil
	}
	return done, recs, true, nil
}
