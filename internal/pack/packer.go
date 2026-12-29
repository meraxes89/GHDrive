package pack

import (
	"bytes"
	"fmt"
	"io"
	"os"

	"github.com/zeebo/blake3"
)

// PackResult owns a finalized packfile (either in-memory or a 0600 temp file)
// until Close is called.
type PackResult struct {
	BlobID       [32]byte
	TotalLen     int64
	DataLen      int64
	FooterLen    int64
	UniqueCount  int
	Entries      []EntryMeta
	DedupHits    int
	PaddingBytes int64

	// Owned backing storage (exactly one is used).
	mem     []byte
	tmpPath string
	closed  bool
}

// Open returns a read-only io.ReadCloser positioned at byte 0 of the finalized
// packfile (including the GHPK v1 footer).
func (pr *PackResult) Open() (io.ReadCloser, error) {
	if pr == nil || pr.closed {
		return nil, ErrPackClosed
	}
	if pr.tmpPath != "" {
		return os.Open(pr.tmpPath)
	}
	return io.NopCloser(bytes.NewReader(pr.mem)), nil
}

// Spilled reports whether this pack spilled to a temporary file on disk.
func (pr *PackResult) Spilled() bool {
	return pr != nil && pr.tmpPath != ""
}

// TempPath returns the staging file path if spilled (for diagnostics/tests).
func (pr *PackResult) TempPath() string {
	if pr == nil {
		return ""
	}
	return pr.tmpPath
}

// Close releases memory or deletes the staging temp file idempotently.
func (pr *PackResult) Close() error {
	if pr == nil || pr.closed {
		return nil
	}
	pr.closed = true
	pr.mem = nil
	if pr.tmpPath != "" {
		p := pr.tmpPath
		pr.tmpPath = ""
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Packer packs small regular files (< StandaloneThreshold) into bounded packs
// with hybrid 4 MiB frame alignment, intra-pack deduplication, a GHPK v1 footer,
// and automatic 4 MiB RAM -> disk spillover.
//
// After Flush, ownership of the staging storage transfers to *PackResult and
// Packer resets cleanly for reuse.
type Packer struct {
	hashKey [32]byte
	opts    Options

	mem       bytes.Buffer
	tmp       *os.File
	tmpPath   string
	dataLen   int64
	padding   int64
	dedupHits int

	footerEntries []FooterEntry
	entries       []EntryMeta
	seen          map[[32]byte]BlobRef
	closed        bool
}

// NewPacker constructs a reusable Packer using hashKey (S2 HashKey) and opts.
func NewPacker(hashKey [32]byte, opts Options) (*Packer, error) {
	norm, err := opts.WithDefaults()
	if err != nil {
		return nil, err
	}
	return &Packer{
		hashKey: hashKey,
		opts:    norm,
		seen:    make(map[[32]byte]BlobRef),
	}, nil
}

// EntryCount returns the total number of logical entries added to the open pack.
func (p *Packer) EntryCount() int {
	return len(p.entries)
}

// UniqueCount returns the number of unique physical entries in the open pack.
func (p *Packer) UniqueCount() int {
	return len(p.footerEntries)
}

// DataLen returns the current pack plaintext data length (excluding footer).
func (p *Packer) DataLen() int64 {
	return p.dataLen
}

// Add appends a small regular file (0 < size < StandaloneThreshold) to the open
// pack. If adding it would exceed MaxPackSize or MaxPackEntries, Add returns
// ErrPackFull without mutating the open pack (caller should Flush and retry).
//
// Note: MaxPackSize/MaxPackEntries pre-checks are conservative — a duplicate
// entry that hits intra-pack dedup adds 0 bytes and 0 footer entries, so an
// early ErrPackFull is harmless.
//
// Returns (EntryMeta, deduplicated, error). EntryMeta.Refs[0].BlobID is stamped
// when Flush is called.
func (p *Packer) Add(fileKey string, size int64, r io.Reader) (EntryMeta, bool, error) {
	if p.closed {
		return EntryMeta{}, false, ErrPackClosed
	}
	if size <= 0 {
		return EntryMeta{}, false, fmt.Errorf("%w: packer requires size > 0, got %d", ErrInvalidSize, size)
	}
	if size >= p.opts.StandaloneThreshold {
		return EntryMeta{}, false, fmt.Errorf("%w: size %d >= standalone threshold %d", ErrEntryTooLarge, size, p.opts.StandaloneThreshold)
	}
	if size+FooterSize(1) > p.opts.PackSize {
		return EntryMeta{}, false, fmt.Errorf("%w: size %d exceeds pack size %d", ErrEntryTooLarge, size, p.opts.PackSize)
	}

	// Conservative capacity check before reading r.
	padLen := p.alignPadFor(p.dataLen, size)
	projectedFooter := FooterSize(len(p.footerEntries) + 1)
	if len(p.footerEntries) >= p.opts.MaxPackEntries || p.dataLen+padLen+size+projectedFooter > p.opts.PackSize {
		return EntryMeta{}, false, ErrPackFull
	}

	// Stage entry after recording rollback point so a dedup hit or read error
	// cleanly rewinds without polluting dataLen or pack bytes.
	prevLen := p.dataLen
	prevPad := p.padding
	hadSpill := p.tmp != nil

	if padLen > 0 {
		if err := p.writeZeros(padLen); err != nil {
			_ = p.rollback(prevLen, prevPad, hadSpill)
			return EntryMeta{}, false, err
		}
	}
	entryOffset := p.dataLen

	hasher, err := blake3.NewKeyed(p.hashKey[:])
	if err != nil {
		_ = p.rollback(prevLen, prevPad, hadSpill)
		return EntryMeta{}, false, err
	}

	buf := make([]byte, 32*1024)
	var written int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if written+int64(n) > size {
				_ = p.rollback(prevLen, prevPad, hadSpill)
				return EntryMeta{}, false, fmt.Errorf("%w: reader exceeded declared size %d", ErrInvalidSize, size)
			}
			if err := p.writeBytes(buf[:n]); err != nil {
				_ = p.rollback(prevLen, prevPad, hadSpill)
				return EntryMeta{}, false, err
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = p.rollback(prevLen, prevPad, hadSpill)
			return EntryMeta{}, false, rerr
		}
	}
	if written != size {
		_ = p.rollback(prevLen, prevPad, hadSpill)
		return EntryMeta{}, false, fmt.Errorf("%w: read %d bytes, expected %d", ErrInvalidSize, written, size)
	}

	var digest [32]byte
	hasher.Sum(digest[:0])

	// Intra-pack dedup: rewind staging bytes if this exact ContentHash is already present.
	if existing, ok := p.seen[digest]; ok {
		if err := p.rollback(prevLen, prevPad, hadSpill); err != nil {
			return EntryMeta{}, false, err
		}
		p.dedupHits++
		meta := EntryMeta{
			FileKey:     fileKey,
			Size:        size,
			ContentHash: digest,
			Refs:        []BlobRef{existing},
		}
		p.entries = append(p.entries, meta)
		return meta, true, nil
	}

	p.padding += padLen
	ref := BlobRef{Offset: entryOffset, Length: size}
	p.seen[digest] = ref
	p.footerEntries = append(p.footerEntries, FooterEntry{
		Offset:      uint64(entryOffset),
		Length:      uint64(size),
		ContentHash: digest,
	})
	meta := EntryMeta{
		FileKey:     fileKey,
		Size:        size,
		ContentHash: digest,
		Refs:        []BlobRef{ref},
	}
	p.entries = append(p.entries, meta)
	return meta, false, nil
}

// Flush appends the GHPK v1 footer, computes the exact pack BlobID = BLAKE3_keyed(pack),
// stamps BlobID onto every returned EntryMeta, transfers staging storage to the
// returned *PackResult, and resets Packer for reuse.
// Returns (nil, nil) if the open pack is empty.
func (p *Packer) Flush() (*PackResult, error) {
	if p.closed {
		return nil, ErrPackClosed
	}
	if len(p.entries) == 0 {
		return nil, nil
	}

	footerBytes, err := EncodeFooter(p.footerEntries)
	if err != nil {
		return nil, err
	}
	dataLen := p.dataLen
	if err := p.writeBytes(footerBytes); err != nil {
		return nil, err
	}
	totalLen := p.dataLen

	// Compute pack-level BlobID strictly over the finalized pack (data + padding + footer).
	packHasher, err := blake3.NewKeyed(p.hashKey[:])
	if err != nil {
		return nil, err
	}

	res := &PackResult{
		TotalLen:     totalLen,
		DataLen:      dataLen,
		FooterLen:    int64(len(footerBytes)),
		UniqueCount:  len(p.footerEntries),
		DedupHits:    p.dedupHits,
		PaddingBytes: p.padding,
	}

	if p.tmp != nil {
		if _, err := p.tmp.Seek(0, io.SeekStart); err != nil {
			_ = p.Abort()
			return nil, err
		}
		if _, err := io.Copy(packHasher, p.tmp); err != nil {
			_ = p.Abort()
			return nil, err
		}
		if err := p.tmp.Close(); err != nil {
			_ = os.Remove(p.tmpPath)
			p.resetState()
			return nil, err
		}
		res.tmpPath = p.tmpPath
	} else {
		memCopy := make([]byte, p.mem.Len())
		copy(memCopy, p.mem.Bytes())
		_, _ = packHasher.Write(memCopy)
		res.mem = memCopy
	}

	var blobID [32]byte
	packHasher.Sum(blobID[:0])
	res.BlobID = blobID

	// Stamp finalized BlobID onto every EntryMeta.
	entries := make([]EntryMeta, len(p.entries))
	for i, e := range p.entries {
		refs := make([]BlobRef, len(e.Refs))
		copy(refs, e.Refs)
		for j := range refs {
			refs[j].BlobID = blobID
		}
		e.Refs = refs
		entries[i] = e
	}
	res.Entries = entries

	// Reset packer without deleting res.tmpPath (ownership transferred to res).
	p.resetState()
	return res, nil
}

// Abort discards any uncommitted staging data and removes the temp file if any.
func (p *Packer) Abort() error {
	var firstErr error
	if p.tmp != nil {
		if err := p.tmp.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if p.tmpPath != "" {
		if err := os.Remove(p.tmpPath); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	p.resetState()
	return firstErr
}

// Close aborts any uncommitted pack and marks Packer closed.
func (p *Packer) Close() error {
	if p.closed {
		return nil
	}
	err := p.Abort()
	p.closed = true
	return err
}

func (p *Packer) resetState() {
	p.mem.Reset()
	p.tmp = nil
	p.tmpPath = ""
	p.dataLen = 0
	p.padding = 0
	p.dedupHits = 0
	p.footerEntries = nil
	p.entries = nil
	p.seen = make(map[[32]byte]BlobRef)
}

func (p *Packer) alignPadFor(currentOffset, entrySize int64) int64 {
	if entrySize < p.opts.AlignMinEntry || p.opts.AlignGapLimit == 0 {
		return 0
	}
	mod := currentOffset % p.opts.FrameSize
	if mod == 0 {
		return 0 // Already cleanly aligned to a frame boundary.
	}
	rem := p.opts.FrameSize - mod
	if rem <= p.opts.AlignGapLimit {
		return rem
	}
	return 0
}

func (p *Packer) ensureSpill(additional int64) error {
	if p.tmp != nil {
		return nil
	}
	if p.dataLen+additional <= p.opts.MemorySpillBytes {
		return nil
	}
	f, err := os.CreateTemp(p.opts.TempDir, "ghdrive-pack-*")
	if err != nil {
		return err
	}
	if p.mem.Len() > 0 {
		if _, err := f.Write(p.mem.Bytes()); err != nil {
			name := f.Name()
			_ = f.Close()
			_ = os.Remove(name)
			return err
		}
		p.mem.Reset()
	}
	p.tmp = f
	p.tmpPath = f.Name()
	return nil
}

func (p *Packer) writeBytes(b []byte) error {
	if err := p.ensureSpill(int64(len(b))); err != nil {
		return err
	}
	if p.tmp != nil {
		n, err := p.tmp.Write(b)
		p.dataLen += int64(n)
		return err
	}
	n, err := p.mem.Write(b)
	p.dataLen += int64(n)
	return err
}

func (p *Packer) writeZeros(n int64) error {
	const block = 32 * 1024
	var zeros [block]byte
	for n > 0 {
		chunk := n
		if chunk > block {
			chunk = block
		}
		if err := p.writeBytes(zeros[:chunk]); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

func (p *Packer) rollback(prevLen, prevPad int64, hadSpill bool) error {
	p.padding = prevPad
	p.dataLen = prevLen
	if p.tmp != nil {
		if !hadSpill && prevLen <= p.opts.MemorySpillBytes {
			// Restore back to memory and drop the temp file.
			if _, err := p.tmp.Seek(0, io.SeekStart); err != nil {
				return err
			}
			p.mem.Reset()
			if prevLen > 0 {
				if _, err := io.CopyN(&p.mem, p.tmp, prevLen); err != nil {
					return err
				}
			}
			name := p.tmpPath
			_ = p.tmp.Close()
			p.tmp = nil
			p.tmpPath = ""
			if name != "" {
				_ = os.Remove(name)
			}
			return nil
		}
		if err := p.tmp.Truncate(prevLen); err != nil {
			return err
		}
		if _, err := p.tmp.Seek(prevLen, io.SeekStart); err != nil {
			return err
		}
		return nil
	}
	p.mem.Truncate(int(prevLen))
	return nil
}
