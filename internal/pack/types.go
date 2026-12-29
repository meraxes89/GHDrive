package pack

import (
	"fmt"

	"github.com/meraxes89/GHDrive/internal/crypto"
)

const (
	// ChunkAlgoFixed64MPack identifies the v1 fixed-chunk + packfile layout.
	ChunkAlgoFixed64MPack = "fixed-64m-pack"

	DefaultChunkSize           int64 = 64 * 1024 * 1024 // 64 MiB
	DefaultPackSize            int64 = 64 * 1024 * 1024 // 64 MiB
	DefaultStandaloneThreshold int64 = 16 * 1024 * 1024 // 16 MiB (ChunkSize / 4)
	DefaultFrameSize           int64 = int64(crypto.DefaultFrameSize)
	DefaultAlignMinEntry       int64 = 1 * 1024 * 1024 // 1 MiB
	DefaultAlignGapLimit       int64 = 512 * 1024      // 512 KiB
	DefaultMaxPackEntries      int   = 4096
	DefaultMemorySpillBytes    int64 = 4 * 1024 * 1024 // 4 MiB
)

// PlacementMode classifies how a regular file of a given size should be stored.
type PlacementMode int

const (
	PlacementEmpty      PlacementMode = iota // 0 bytes: zero blobs
	PlacementPack                            // 0 < size < StandaloneThreshold
	PlacementStandalone                      // StandaloneThreshold <= size < ChunkSize
	PlacementChunked                         // size >= ChunkSize
)

// String returns a human-readable label for m.
func (m PlacementMode) String() string {
	switch m {
	case PlacementEmpty:
		return "empty"
	case PlacementPack:
		return "pack"
	case PlacementStandalone:
		return "standalone"
	case PlacementChunked:
		return "chunked"
	default:
		return fmt.Sprintf("unknown(%d)", int(m))
	}
}

// Options configures Chunker and Packer behavior. Zero fields fall back to
// Default* constants when normalized via WithDefaults().
type Options struct {
	ChunkSize           int64
	PackSize            int64
	StandaloneThreshold int64
	FrameSize           int64
	AlignMinEntry       int64
	AlignGapLimit       int64
	MaxPackEntries      int
	MemorySpillBytes    int64
	TempDir             string // Spillover directory (e.g. config.RepoCacheDir())
}

// DefaultOptions returns a valid Options populated with locked v2 defaults.
func DefaultOptions() Options {
	return Options{
		ChunkSize:           DefaultChunkSize,
		PackSize:            DefaultPackSize,
		StandaloneThreshold: DefaultStandaloneThreshold,
		FrameSize:           DefaultFrameSize,
		AlignMinEntry:       DefaultAlignMinEntry,
		AlignGapLimit:       DefaultAlignGapLimit,
		MaxPackEntries:      DefaultMaxPackEntries,
		MemorySpillBytes:    DefaultMemorySpillBytes,
	}
}

// WithDefaults fills unset fields with Default* values and validates bounds.
func (o Options) WithDefaults() (Options, error) {
	if o.ChunkSize == 0 {
		o.ChunkSize = DefaultChunkSize
	}
	if o.PackSize == 0 {
		o.PackSize = DefaultPackSize
	}
	if o.StandaloneThreshold == 0 {
		o.StandaloneThreshold = o.ChunkSize / 4
		if o.StandaloneThreshold == 0 {
			o.StandaloneThreshold = 1
		}
	}
	if o.FrameSize == 0 {
		o.FrameSize = DefaultFrameSize
	}
	if o.AlignMinEntry == 0 {
		o.AlignMinEntry = DefaultAlignMinEntry
	}
	if o.AlignGapLimit == 0 {
		o.AlignGapLimit = DefaultAlignGapLimit
		if o.AlignGapLimit >= o.FrameSize {
			o.AlignGapLimit = o.FrameSize / 8
		}
	}
	if o.MaxPackEntries == 0 {
		o.MaxPackEntries = DefaultMaxPackEntries
	}
	if o.MemorySpillBytes == 0 {
		o.MemorySpillBytes = DefaultMemorySpillBytes
	}

	if o.ChunkSize <= 0 {
		return Options{}, fmt.Errorf("%w: ChunkSize must be > 0, got %d", ErrInvalidOptions, o.ChunkSize)
	}
	if o.PackSize <= 0 {
		return Options{}, fmt.Errorf("%w: PackSize must be > 0, got %d", ErrInvalidOptions, o.PackSize)
	}
	if o.StandaloneThreshold <= 0 || o.StandaloneThreshold > o.ChunkSize {
		return Options{}, fmt.Errorf("%w: StandaloneThreshold %d outside (0, %d]", ErrInvalidOptions, o.StandaloneThreshold, o.ChunkSize)
	}
	if o.FrameSize < int64(crypto.MinFrameSize) || o.FrameSize > int64(crypto.MaxFrameSize) {
		return Options{}, fmt.Errorf("%w: FrameSize %d outside [%d, %d]", ErrInvalidOptions, o.FrameSize, crypto.MinFrameSize, crypto.MaxFrameSize)
	}
	if o.AlignMinEntry < 0 {
		return Options{}, fmt.Errorf("%w: AlignMinEntry must be >= 0, got %d", ErrInvalidOptions, o.AlignMinEntry)
	}
	if o.AlignGapLimit < 0 || o.AlignGapLimit >= o.FrameSize {
		return Options{}, fmt.Errorf("%w: AlignGapLimit %d outside [0, %d)", ErrInvalidOptions, o.AlignGapLimit, o.FrameSize)
	}
	if o.MaxPackEntries <= 0 {
		return Options{}, fmt.Errorf("%w: MaxPackEntries must be > 0, got %d", ErrInvalidOptions, o.MaxPackEntries)
	}
	if o.MemorySpillBytes < 0 {
		return Options{}, fmt.Errorf("%w: MemorySpillBytes must be >= 0, got %d", ErrInvalidOptions, o.MemorySpillBytes)
	}
	return o, nil
}

// ClassifySize maps a regular file's byte length to its PlacementMode.
func ClassifySize(size int64, opts Options) (PlacementMode, error) {
	if size < 0 {
		return 0, fmt.Errorf("%w: negative file size %d", ErrInvalidSize, size)
	}
	o, err := opts.WithDefaults()
	if err != nil {
		return 0, err
	}
	switch {
	case size == 0:
		return PlacementEmpty, nil
	case size < o.StandaloneThreshold:
		return PlacementPack, nil
	case size < o.ChunkSize:
		return PlacementStandalone, nil
	default:
		return PlacementChunked, nil
	}
}

// EmptyEntry returns a zero-ref EntryMeta for an empty (0-byte) file.
func EmptyEntry(fileKey string, hashKey [32]byte) EntryMeta {
	return EntryMeta{
		FileKey:     fileKey,
		Size:        0,
		ContentHash: crypto.HashBytes(hashKey, nil),
		Refs:        nil,
	}
}

// BlobRef points to a plaintext byte slice inside an immutable encrypted blob.
type BlobRef struct {
	BlobID [32]byte // Keyed BLAKE3-256 of the full blob plaintext
	Offset int64    // Plaintext byte offset within the blob
	Length int64    // Plaintext byte length of this slice
}

// EntryMeta records a single logical file mapped to one or more BlobRefs.
// FileKey is caller-only correlation metadata and is NEVER written into pack bytes.
type EntryMeta struct {
	FileKey     string
	Size        int64
	ContentHash [32]byte // Keyed BLAKE3-256 of the complete file plaintext
	Refs        []BlobRef
}

// ChunkInfo describes one fixed-size chunk (or standalone blob) produced by Chunker.
type ChunkInfo struct {
	Index  int
	Offset int64
	Length int64
	BlobID [32]byte
}
