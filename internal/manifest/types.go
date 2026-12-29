package manifest

import (
	"encoding/binary"
	"fmt"
	"path"
	"strings"

	"github.com/meraxes89/GHDrive/internal/pack"
)

const (
	VaultMagic    = "GHDRIVE-VAULT"
	VaultVersion  = 1
	VaultTag      = "meta-vault"
	VaultFile     = "vault.json"
	KeyCheckFile  = "keycheck.enc"
	SnapTagPrefix = "meta-snap-"
	MetaTagPrefix = "meta-"

	RefsBlobVersion byte = 0x01
	RefsBlobEntrySz      = 48 // 32B BlobID + 8B Offset + 8B Length

	MaxPathBytes    = 4096
	MaxRefsPerEntry = 16_384
)

// EntryKind classifies a logical manifest entry.
type EntryKind uint8

const (
	KindFile      EntryKind = 0
	KindDir       EntryKind = 1
	KindTombstone EntryKind = 2
)

// BlobKind classifies a physical data blob.
type BlobKind uint8

const (
	BlobPack       BlobKind = 0
	BlobChunk      BlobKind = 1
	BlobStandalone BlobKind = 2
)

// KDFSpec stores the remote Argon2id derivation parameters in meta-vault/vault.json.
type KDFSpec struct {
	Algo      string `json:"algo"`       // "argon2id"
	SaltB64   string `json:"salt_b64"`   // base64-encoded 32-byte salt
	MemoryKiB uint32 `json:"memory_kib"` // e.g. 65536 (64 MiB)
	Time      uint32 `json:"time"`       // e.g. 3
	Threads   uint8  `json:"threads"`    // e.g. 1..4
}

// VaultHeader is the immutable root descriptor stored in meta-vault/vault.json.
type VaultHeader struct {
	Magic     string  `json:"magic"`
	Version   uint32  `json:"version"`
	VaultID   string  `json:"vault_id"`
	KDF       KDFSpec `json:"kdf"`
	ChunkAlgo string  `json:"chunk_algo"`
	CreatedAt string  `json:"created_at"`
}

// FileEntry is a materialized entry in the logical LWW-Element-Map.
type FileEntry struct {
	Path        string
	Kind        EntryKind
	Size        int64
	Mode        uint32
	ModTimeNS   int64
	ContentHash [32]byte
	ChunkAlgo   string
	Refs        []pack.BlobRef
	HLC         HLC
	DeviceID    string
}

// BlobGCState tracks two-phase GC lifecycle per (blob_id, release_tag).
type BlobGCState uint8

const (
	BlobGCLive     BlobGCState = 0
	BlobGCRetiring BlobGCState = 1
	BlobGCDeleted  BlobGCState = 2
)

// BlobRecord describes one physical location (release tag) holding a blob.
type BlobRecord struct {
	BlobID      [32]byte
	ReleaseTag  string
	EncSize     int64
	PlainSize   int64
	Kind        BlobKind
	CreatedHLC  HLC
	DeviceID    string
	GCState     BlobGCState
	GCMarkedHLC HLC
	GCHLC       HLC
	GCDeviceID  string
}

// OpKind identifies a mutation inside an Event.
type OpKind uint8

const (
	OpPut       OpKind = 0x10
	OpDelete    OpKind = 0x11
	OpMove      OpKind = 0x12
	OpBlobState OpKind = 0x14
)

// EventOp is one validated operation inside an immutable Event delta.
type EventOp struct {
	Kind        OpKind
	Path        string // Target path (for OpPut, OpDelete) or NewPath (for OpMove)
	OldPath     string // Only used when Kind == OpMove
	EntryKind   EntryKind
	Size        int64
	Mode        uint32
	ModTimeNS   int64
	ContentHash [32]byte
	ChunkAlgo   string
	Refs        []pack.BlobRef
	InlineBlobs []BlobRecord

	// OpBlobState fields (Kind == OpBlobState).
	BlobID      [32]byte
	ReleaseTag  string
	BlobState   BlobGCState
	StateReason uint8
}

// Event is an immutable control-plane delta stored as evt_<hlc>_<devID>_<seq>.enc.
type Event struct {
	DeviceID string
	Seq      uint64
	HLC      HLC
	Ops      []EventOp
}

// SnapHeader is the header record of an immutable GHM1 snapshot.
type SnapHeader struct {
	DeviceID      string
	SnapSeq       uint64
	CreatedHLC    HLC
	PurgeFloorHLC HLC
	IncludedSeq   SeqSet
	EntryCount    uint64
	BlobCount     uint64
}

// ValidateLogicalPath enforces canonical POSIX relative paths without leading
// slash, traversal segments, backslashes, NUL bytes, or double slashes.
func ValidateLogicalPath(p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	if len(p) > MaxPathBytes {
		return fmt.Errorf("%w: path exceeds %d bytes", ErrInvalidPath, MaxPathBytes)
	}
	if strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%w: illegal character in %q", ErrInvalidPath, p)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("%w: leading or trailing slash in %q", ErrInvalidPath, p)
	}
	if strings.Contains(p, "//") {
		return fmt.Errorf("%w: double slash in %q", ErrInvalidPath, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: illegal segment %q in %q", ErrInvalidPath, seg, p)
		}
	}
	return nil
}

// SplitParentName returns (parentPath, baseName) for a validated logical path.
// Top-level entries have parentPath == "".
func SplitParentName(p string) (string, string) {
	dir := path.Dir(p)
	if dir == "." {
		return "", p
	}
	return dir, path.Base(p)
}

// ValidateRefs checks Size vs Refs sum and uint64 overflow bounds.
func ValidateRefs(size int64, refs []pack.BlobRef) error {
	if size < 0 {
		return fmt.Errorf("%w: negative size %d", ErrInvalidOp, size)
	}
	if len(refs) > MaxRefsPerEntry {
		return fmt.Errorf("%w: refs count %d exceeds cap %d", ErrInvalidOp, len(refs), MaxRefsPerEntry)
	}
	if size == 0 {
		if len(refs) != 0 {
			return fmt.Errorf("%w: zero-size entry must have 0 refs, got %d", ErrInvalidOp, len(refs))
		}
		return nil
	}
	if len(refs) == 0 {
		return fmt.Errorf("%w: non-zero entry (size=%d) must have >= 1 ref", ErrInvalidOp, size)
	}
	var sum int64
	for i, r := range refs {
		if r.Offset < 0 || r.Length <= 0 {
			return fmt.Errorf("%w: ref %d invalid offset=%d length=%d", ErrInvalidOp, i, r.Offset, r.Length)
		}
		if r.Offset > int64(^uint64(0)>>1)-r.Length {
			return fmt.Errorf("%w: ref %d offset+length overflows int64", ErrInvalidOp, i)
		}
		if sum > int64(^uint64(0)>>1)-r.Length {
			return fmt.Errorf("%w: refs total length overflows int64", ErrInvalidOp)
		}
		sum += r.Length
	}
	if sum != size {
		return fmt.Errorf("%w: refs sum %d != entry size %d", ErrInvalidOp, sum, size)
	}
	return nil
}

// ValidateEvent checks structural invariants across all ops in ev.
func ValidateEvent(ev *Event) error {
	if ev.DeviceID == "" {
		return fmt.Errorf("%w: empty device_id", ErrInvalidOp)
	}
	if ev.Seq == 0 {
		return fmt.Errorf("%w: seq must be >= 1", ErrInvalidOp)
	}
	if err := ev.HLC.Validate(); err != nil {
		return err
	}
	seenTargets := make(map[string]struct{}, len(ev.Ops))
	for i, op := range ev.Ops {
		switch op.Kind {
		case OpPut:
			if err := ValidateLogicalPath(op.Path); err != nil {
				return fmt.Errorf("op %d: %w", i, err)
			}
			if op.EntryKind != KindFile && op.EntryKind != KindDir {
				return fmt.Errorf("%w: op %d invalid EntryKind %d", ErrInvalidOp, i, op.EntryKind)
			}
			if op.EntryKind == KindDir {
				if op.Size != 0 || len(op.Refs) != 0 {
					return fmt.Errorf("%w: op %d dir cannot have size or refs", ErrInvalidOp, i)
				}
			} else if err := ValidateRefs(op.Size, op.Refs); err != nil {
				return fmt.Errorf("op %d: %w", i, err)
			}
			if _, dup := seenTargets[op.Path]; dup {
				return fmt.Errorf("%w: duplicate target path %q in event", ErrInvalidOp, op.Path)
			}
			seenTargets[op.Path] = struct{}{}
		case OpDelete:
			if err := ValidateLogicalPath(op.Path); err != nil {
				return fmt.Errorf("op %d: %w", i, err)
			}
			if _, dup := seenTargets[op.Path]; dup {
				return fmt.Errorf("%w: duplicate target path %q in event", ErrInvalidOp, op.Path)
			}
			seenTargets[op.Path] = struct{}{}
		case OpMove:
			if err := ValidateLogicalPath(op.OldPath); err != nil {
				return fmt.Errorf("op %d oldPath: %w", i, err)
			}
			if err := ValidateLogicalPath(op.Path); err != nil {
				return fmt.Errorf("op %d newPath: %w", i, err)
			}
			if op.OldPath == op.Path {
				return fmt.Errorf("%w: op %d move source == dest %q", ErrInvalidOp, i, op.Path)
			}
			if strings.HasPrefix(op.Path, op.OldPath+"/") {
				return fmt.Errorf("%w: op %d cannot move %q into its own subtree %q", ErrInvalidOp, i, op.OldPath, op.Path)
			}
			if op.EntryKind != KindFile && op.EntryKind != KindDir {
				return fmt.Errorf("%w: op %d invalid EntryKind %d", ErrInvalidOp, i, op.EntryKind)
			}
			if op.EntryKind == KindFile {
				if err := ValidateRefs(op.Size, op.Refs); err != nil {
					return fmt.Errorf("op %d: %w", i, err)
				}
			}
			if _, dup := seenTargets[op.OldPath]; dup {
				return fmt.Errorf("%w: duplicate target path %q in event", ErrInvalidOp, op.OldPath)
			}
			if _, dup := seenTargets[op.Path]; dup {
				return fmt.Errorf("%w: duplicate target path %q in event", ErrInvalidOp, op.Path)
			}
			seenTargets[op.OldPath] = struct{}{}
			seenTargets[op.Path] = struct{}{}
		case OpBlobState:
			if op.ReleaseTag == "" {
				return fmt.Errorf("%w: op %d OpBlobState missing release_tag", ErrInvalidOp, i)
			}
			if op.BlobState > BlobGCDeleted {
				return fmt.Errorf("%w: op %d invalid BlobState %d", ErrInvalidOp, i, op.BlobState)
			}
		default:
			return fmt.Errorf("%w: op %d unknown kind 0x%02x", ErrInvalidOp, i, op.Kind)
		}
	}
	return nil
}

// EncodeRefs serializes refs as [1B version=0x01] || N*[32B BlobID | 8B Off | 8B Len].
func EncodeRefs(refs []pack.BlobRef) []byte {
	out := make([]byte, 1+len(refs)*RefsBlobEntrySz)
	out[0] = RefsBlobVersion
	for i, r := range refs {
		base := 1 + i*RefsBlobEntrySz
		copy(out[base:base+32], r.BlobID[:])
		binary.LittleEndian.PutUint64(out[base+32:base+40], uint64(r.Offset))
		binary.LittleEndian.PutUint64(out[base+40:base+48], uint64(r.Length))
	}
	return out
}

// DecodeRefs deserializes a binary blob produced by EncodeRefs.
func DecodeRefs(raw []byte) ([]pack.BlobRef, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] != RefsBlobVersion {
		return nil, fmt.Errorf("%w: unknown refs blob version 0x%02x", ErrCorruptEvent, raw[0])
	}
	body := raw[1:]
	if len(body)%RefsBlobEntrySz != 0 {
		return nil, fmt.Errorf("%w: invalid refs blob length %d", ErrCorruptEvent, len(raw))
	}
	n := len(body) / RefsBlobEntrySz
	if n > MaxRefsPerEntry {
		return nil, fmt.Errorf("%w: refs count %d exceeds cap %d", ErrCorruptEvent, n, MaxRefsPerEntry)
	}
	if n == 0 {
		return nil, nil
	}
	refs := make([]pack.BlobRef, n)
	for i := 0; i < n; i++ {
		base := i * RefsBlobEntrySz
		copy(refs[i].BlobID[:], body[base:base+32])
		off := binary.LittleEndian.Uint64(body[base+32 : base+40])
		length := binary.LittleEndian.Uint64(body[base+40 : base+48])
		if off > uint64(^uint64(0)>>1) || length > uint64(^uint64(0)>>1) {
			return nil, fmt.Errorf("%w: ref %d overflows int64", ErrCorruptEvent, i)
		}
		refs[i].Offset = int64(off)
		refs[i].Length = int64(length)
	}
	return refs, nil
}

// EventAssetName returns evt_<16hex-hlc>_<devID>_<12hex-seq>.enc.
func EventAssetName(hlc HLC, devID string, seq uint64) (string, error) {
	hx, err := hlc.Hex()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("evt_%s_%s_%012x.enc", hx, devID, seq), nil
}

// SnapAssetName returns snap_<16hex-hlc>_<devID>_<12hex-seq>.enc.
func SnapAssetName(hlc HLC, devID string, seq uint64) (string, error) {
	hx, err := hlc.Hex()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("snap_%s_%s_%012x.enc", hx, devID, seq), nil
}

// ParseEventAssetName parses evt_<16hex-hlc>_<devID>_<12hex-seq>.enc.
func ParseEventAssetName(name string) (hlc HLC, devID string, seq uint64, ok bool) {
	if !strings.HasPrefix(name, "evt_") || !strings.HasSuffix(name, ".enc") {
		return HLC{}, "", 0, false
	}
	core := strings.TrimSuffix(strings.TrimPrefix(name, "evt_"), ".enc")
	parts := strings.Split(core, "_")
	if len(parts) != 3 {
		return HLC{}, "", 0, false
	}
	h, err := ParseHLCHex(parts[0])
	if err != nil || parts[1] == "" || len(parts[2]) != 12 {
		return HLC{}, "", 0, false
	}
	var parsedSeq uint64
	if _, err := fmt.Sscanf(parts[2], "%012x", &parsedSeq); err != nil || parsedSeq == 0 {
		return HLC{}, "", 0, false
	}
	return h, parts[1], parsedSeq, true
}

// ParseSnapAssetName parses snap_<16hex-hlc>_<devID>_<12hex-seq>.enc.
func ParseSnapAssetName(name string) (hlc HLC, devID string, seq uint64, ok bool) {
	if !strings.HasPrefix(name, "snap_") || !strings.HasSuffix(name, ".enc") {
		return HLC{}, "", 0, false
	}
	core := strings.TrimSuffix(strings.TrimPrefix(name, "snap_"), ".enc")
	parts := strings.Split(core, "_")
	if len(parts) != 3 {
		return HLC{}, "", 0, false
	}
	h, err := ParseHLCHex(parts[0])
	if err != nil || parts[1] == "" || len(parts[2]) != 12 {
		return HLC{}, "", 0, false
	}
	var parsedSeq uint64
	if _, err := fmt.Sscanf(parts[2], "%012x", &parsedSeq); err != nil || parsedSeq == 0 {
		return HLC{}, "", 0, false
	}
	return h, parts[1], parsedSeq, true
}

// MetaVolumeTag returns meta-<devID>-NNNNN.
func MetaVolumeTag(devID string, num int) string {
	return fmt.Sprintf("meta-%s-%05d", devID, num)
}

// SnapVolumeTag returns meta-snap-NNNNN.
func SnapVolumeTag(num int) string {
	return fmt.Sprintf("meta-snap-%05d", num)
}
