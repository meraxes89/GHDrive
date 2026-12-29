package pack

import (
	"fmt"
	"io"
	"os"

	"github.com/zeebo/blake3"
)

// ChunkerResult describes a completed chunking pass over a standalone or large file.
type ChunkerResult struct {
	Size        int64
	ContentHash [32]byte
	Chunks      []ChunkInfo
}

// Chunker splits files (>= StandaloneThreshold) into fixed-size content-addressed
// chunks without holding an entire chunk in memory.
type Chunker struct {
	hashKey [32]byte
	opts    Options
}

// NewChunker constructs a Chunker using hashKey (S2 HashKey) and opts.
func NewChunker(hashKey [32]byte, opts Options) (*Chunker, error) {
	norm, err := opts.WithDefaults()
	if err != nil {
		return nil, err
	}
	return &Chunker{
		hashKey: hashKey,
		opts:    norm,
	}, nil
}

// PlanSeekable performs a fast two-pass hash plan over a seekable reader
// (e.g. *os.File) with zero extra disk copy. It returns per-chunk BlobIDs and
// the whole-file ContentHash, and leaves rs positioned at its original offset.
func (c *Chunker) PlanSeekable(rs io.ReadSeeker, declaredSize int64) (ChunkerResult, error) {
	if declaredSize < 0 {
		return ChunkerResult{}, fmt.Errorf("%w: negative size %d", ErrInvalidSize, declaredSize)
	}
	startOff, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return ChunkerResult{}, err
	}

	fileHasher, err := blake3.NewKeyed(c.hashKey[:])
	if err != nil {
		return ChunkerResult{}, err
	}

	if declaredSize == 0 {
		var h [32]byte
		fileHasher.Sum(h[:0])
		return ChunkerResult{Size: 0, ContentHash: h}, nil
	}

	var chunks []ChunkInfo
	var totalRead int64
	buf := make([]byte, 32*1024)

	for idx := 0; ; idx++ {
		chunkHasher, err := blake3.NewKeyed(c.hashKey[:])
		if err != nil {
			return ChunkerResult{}, err
		}
		var chunkLen int64
		for chunkLen < c.opts.ChunkSize {
			toRead := int64(len(buf))
			if rem := c.opts.ChunkSize - chunkLen; rem < toRead {
				toRead = rem
			}
			n, rerr := rs.Read(buf[:toRead])
			if n > 0 {
				_, _ = chunkHasher.Write(buf[:n])
				_, _ = fileHasher.Write(buf[:n])
				chunkLen += int64(n)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				_, _ = rs.Seek(startOff, io.SeekStart)
				return ChunkerResult{}, rerr
			}
		}
		if chunkLen == 0 {
			break
		}
		var blobID [32]byte
		chunkHasher.Sum(blobID[:0])
		chunks = append(chunks, ChunkInfo{
			Index:  idx,
			Offset: totalRead,
			Length: chunkLen,
			BlobID: blobID,
		})
		totalRead += chunkLen
		if chunkLen < c.opts.ChunkSize {
			break
		}
	}

	if _, err := rs.Seek(startOff, io.SeekStart); err != nil {
		return ChunkerResult{}, err
	}
	if totalRead != declaredSize {
		return ChunkerResult{}, fmt.Errorf("%w: read %d bytes, expected %d", ErrInvalidSize, totalRead, declaredSize)
	}

	var contentHash [32]byte
	fileHasher.Sum(contentHash[:0])
	return ChunkerResult{
		Size:        totalRead,
		ContentHash: contentHash,
		Chunks:      chunks,
	}, nil
}

// OpenChunkReader seeks a read-only copy of a chunk from rs using io.NewSectionReader
// semantics when given an io.ReaderAt.
func OpenChunkReader(ra io.ReaderAt, info ChunkInfo) io.Reader {
	return io.NewSectionReader(ra, info.Offset, info.Length)
}

// StagedChunk is a chunk streamed from a non-seekable io.Reader into a 0600
// staging temp file so S2 receives both BlobID and exact PlaintextLen before
// frame 0 is encrypted.
type StagedChunk struct {
	Info ChunkInfo
	path string
}

// Open opens the staged chunk file for reading.
func (sc *StagedChunk) Open() (io.ReadCloser, error) {
	if sc == nil || sc.path == "" {
		return nil, ErrPackClosed
	}
	return os.Open(sc.path)
}

// Close deletes the staged chunk temp file idempotently.
func (sc *StagedChunk) Close() error {
	if sc == nil || sc.path == "" {
		return nil
	}
	p := sc.path
	sc.path = ""
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SplitStream streams a non-seekable io.Reader into disk-staged chunks, calling
// onChunk once per chunk before releasing its temp file via Close. It returns
// the complete ChunkerResult once EOF is reached.
func (c *Chunker) SplitStream(r io.Reader, declaredSize int64, onChunk func(*StagedChunk) error) (ChunkerResult, error) {
	if declaredSize < 0 {
		return ChunkerResult{}, fmt.Errorf("%w: negative size %d", ErrInvalidSize, declaredSize)
	}
	fileHasher, err := blake3.NewKeyed(c.hashKey[:])
	if err != nil {
		return ChunkerResult{}, err
	}
	if declaredSize == 0 {
		var h [32]byte
		fileHasher.Sum(h[:0])
		return ChunkerResult{Size: 0, ContentHash: h}, nil
	}

	var chunks []ChunkInfo
	var totalRead int64
	buf := make([]byte, 32*1024)

	for idx := 0; ; idx++ {
		chunkHasher, err := blake3.NewKeyed(c.hashKey[:])
		if err != nil {
			return ChunkerResult{}, err
		}

		var tmp *os.File
		var chunkLen int64
		eofReached := false

		for chunkLen < c.opts.ChunkSize {
			toRead := int64(len(buf))
			if rem := c.opts.ChunkSize - chunkLen; rem < toRead {
				toRead = rem
			}
			n, rerr := r.Read(buf[:toRead])
			if n > 0 {
				if tmp == nil {
					tmp, err = os.CreateTemp(c.opts.TempDir, "ghdrive-chunk-*")
					if err != nil {
						return ChunkerResult{}, err
					}
				}
				if _, werr := tmp.Write(buf[:n]); werr != nil {
					name := tmp.Name()
					_ = tmp.Close()
					_ = os.Remove(name)
					return ChunkerResult{}, werr
				}
				_, _ = chunkHasher.Write(buf[:n])
				_, _ = fileHasher.Write(buf[:n])
				chunkLen += int64(n)
			}
			if rerr == io.EOF {
				eofReached = true
				break
			}
			if rerr != nil {
				if tmp != nil {
					name := tmp.Name()
					_ = tmp.Close()
					_ = os.Remove(name)
				}
				return ChunkerResult{}, rerr
			}
		}

		if chunkLen == 0 {
			break
		}
		tmpName := tmp.Name()
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return ChunkerResult{}, err
		}

		var blobID [32]byte
		chunkHasher.Sum(blobID[:0])
		info := ChunkInfo{
			Index:  idx,
			Offset: totalRead,
			Length: chunkLen,
			BlobID: blobID,
		}
		sc := &StagedChunk{Info: info, path: tmpName}
		if onChunk != nil {
			cbErr := onChunk(sc)
			_ = sc.Close()
			if cbErr != nil {
				return ChunkerResult{}, cbErr
			}
		} else {
			_ = sc.Close()
		}

		chunks = append(chunks, info)
		totalRead += chunkLen
		if eofReached {
			break
		}
	}

	if totalRead != declaredSize {
		return ChunkerResult{}, fmt.Errorf("%w: read %d bytes, expected %d", ErrInvalidSize, totalRead, declaredSize)
	}

	var contentHash [32]byte
	fileHasher.Sum(contentHash[:0])
	return ChunkerResult{
		Size:        totalRead,
		ContentHash: contentHash,
		Chunks:      chunks,
	}, nil
}
