package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// probeSentinel is an odd-second UTC timestamp with distinct ms/us/ns components
// so FAT32 (2s), Android sdcardfs/ext3 (1s), exFAT/coarse NTFS (10ms), and exact
// filesystems (1ns) can all be distinguished in a single metadata probe.
var probeSentinel = time.Date(2020, 1, 2, 3, 4, 5, 123456789, time.UTC)

// probeModifyWindow measures the filesystem timestamp resolution of localRoot
// by creating a unique temporary 0600 file, setting its mtime to probeSentinel,
// reading it back, and removing the file unconditionally.
//
// Returns 0 if the probe fails (e.g. EROFS/EACCES or non-existent directory),
// allowing Tier 3 hash fallback to remain safe.
func probeModifyWindow(localRoot string) (time.Duration, error) {
	info, err := os.Stat(localRoot)
	if err != nil || !info.IsDir() {
		return 0, err
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return 0, err
	}
	probePath := filepath.Join(localRoot, fmt.Sprintf(".ghdrive-probe-%s", hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(probePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	_ = f.Close()
	defer func() { _ = os.Remove(probePath) }()

	if err := os.Chtimes(probePath, probeSentinel, probeSentinel); err != nil {
		return 0, err
	}
	after, err := os.Stat(probePath)
	if err != nil {
		return 0, err
	}
	return quantizeMtimeDiff(after.ModTime().Sub(probeSentinel)), nil
}

func quantizeMtimeDiff(diff time.Duration) time.Duration {
	if diff < 0 {
		diff = -diff
	}
	switch {
	case diff == 0:
		return time.Nanosecond
	case diff <= 10*time.Millisecond:
		return 10 * time.Millisecond
	case diff <= time.Second:
		return time.Second
	case diff <= 2*time.Second:
		return 2 * time.Second
	default:
		// Filesystem shifted by more than 2s (unexpected); stay conservative at 2s.
		return 2 * time.Second
	}
}
