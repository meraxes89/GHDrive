package volume

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

const (
	DataVolumePrefix = "vol-"
	MetaVolumePrefix = "meta-"
	SnapVolumePrefix = "meta-snap-"
	MaxVolumeSeq     = 99999
)

// FormatVolumeTag returns vol-<devID>-NNNNN (1 <= seq <= 99999).
func FormatVolumeTag(devID string, seq int) (string, error) {
	if devID == "" {
		return "", fmt.Errorf("%w: empty device id", ErrInvalidConfig)
	}
	if seq < 1 || seq > MaxVolumeSeq {
		return "", fmt.Errorf("%w: seq %d outside [1, %d]", ErrVolumeSeqOverflow, seq, MaxVolumeSeq)
	}
	return fmt.Sprintf("%s%s-%05d", DataVolumePrefix, devID, seq), nil
}

// ParseVolumeTag parses vol-<devID>-NNNNN, meta-<devID>-NNNNN, or meta-snap-NNNNN.
// Uses the fixed 5-digit trailing sequence so hyphenated device IDs work cleanly.
func ParseVolumeTag(tag string) (prefix string, devID string, seq int, ok bool) {
	switch {
	case strings.HasPrefix(tag, SnapVolumePrefix):
		numStr := strings.TrimPrefix(tag, SnapVolumePrefix)
		if len(numStr) != 5 {
			return "", "", 0, false
		}
		n, err := strconv.Atoi(numStr)
		if err != nil || n < 1 {
			return "", "", 0, false
		}
		return SnapVolumePrefix, "snap", n, true
	case strings.HasPrefix(tag, DataVolumePrefix):
		prefix = DataVolumePrefix
	case strings.HasPrefix(tag, MetaVolumePrefix):
		if tag == "meta-vault" {
			return "", "", 0, false
		}
		prefix = MetaVolumePrefix
	default:
		return "", "", 0, false
	}

	rest := strings.TrimPrefix(tag, prefix)
	sep := strings.LastIndexByte(rest, '-')
	if sep <= 0 || len(rest)-sep-1 != 5 {
		return "", "", 0, false
	}
	devID = rest[:sep]
	n, err := strconv.Atoi(rest[sep+1:])
	if err != nil || n < 1 {
		return "", "", 0, false
	}
	return prefix, devID, n, true
}

// FormatDataAssetName returns c_<64 lowercase hex>.enc (70 chars).
func FormatDataAssetName(blobID [32]byte) string {
	return "c_" + hex.EncodeToString(blobID[:]) + ".enc"
}

// ParseDataAssetName strictly accepts c_<64 lowercase hex>.enc only.
func ParseDataAssetName(name string) ([32]byte, bool) {
	var id [32]byte
	if len(name) != 70 || !strings.HasPrefix(name, "c_") || !strings.HasSuffix(name, ".enc") {
		return id, false
	}
	hx := name[2:66]
	for i := 0; i < len(hx); i++ {
		c := hx[i]
		isLowerHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isLowerHex {
			return id, false
		}
	}
	raw, err := hex.DecodeString(hx)
	if err != nil || len(raw) != 32 {
		return id, false
	}
	copy(id[:], raw)
	return id, true
}
