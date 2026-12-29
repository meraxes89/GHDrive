package manifest

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxHLCWallMS is capped at (1<<47)-1 (~year 6,429 CE) so packed HLC values
	// always keep bit 63 clear and sort identically as uint64 in Go and signed
	// 64-bit INTEGER in SQLite.
	MaxHLCWallMS    int64 = (1 << 47) - 1
	MaxHLCLogical         = math.MaxUint16 // 65,535 ops per ms
	WarnClockDrift        = 5 * time.Minute
	DefaultMaxDrift       = 24 * time.Hour
)

// HLC is a Hybrid Logical Clock combining physical Unix milliseconds with a
// monotonic 16-bit logical counter.
type HLC struct {
	WallMS  int64
	Logical uint16
}

// Validate checks bounds on WallMS.
func (h HLC) Validate() error {
	if h.WallMS < 0 || h.WallMS > MaxHLCWallMS {
		return fmt.Errorf("%w: wall_ms=%d outside [0, %d]", ErrHLCOverflow, h.WallMS, MaxHLCWallMS)
	}
	return nil
}

// Pack encodes h as a sortable non-negative 64-bit value: (WallMS<<16) | Logical.
func (h HLC) Pack() (uint64, error) {
	if err := h.Validate(); err != nil {
		return 0, err
	}
	return (uint64(h.WallMS) << 16) | uint64(h.Logical), nil
}

// PackInt64 encodes h as a non-negative signed int64 for SQLite storage.
func (h HLC) PackInt64() (int64, error) {
	u, err := h.Pack()
	if err != nil {
		return 0, err
	}
	return int64(u), nil
}

// UnpackHLC decodes a packed uint64 produced by Pack.
func UnpackHLC(v uint64) (HLC, error) {
	h := HLC{
		WallMS:  int64(v >> 16),
		Logical: uint16(v & 0xFFFF),
	}
	if err := h.Validate(); err != nil {
		return HLC{}, err
	}
	return h, nil
}

// Hex returns the canonical 16-char lowercase hex encoding of h.Pack().
func (h HLC) Hex() (string, error) {
	u, err := h.Pack()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%016x", u), nil
}

// ParseHLCHex decodes a 16-char hex string produced by Hex.
func ParseHLCHex(s string) (HLC, error) {
	if len(s) != 16 {
		return HLC{}, fmt.Errorf("%w: invalid hlc hex length %d", ErrCorruptEvent, len(s))
	}
	u, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return HLC{}, fmt.Errorf("%w: invalid hlc hex %q: %v", ErrCorruptEvent, s, err)
	}
	return UnpackHLC(u)
}

// IsZero reports whether h is the zero HLC.
func (h HLC) IsZero() bool {
	return h.WallMS == 0 && h.Logical == 0
}

// CompareHLC orders two HLC values chronologically.
func CompareHLC(a, b HLC) int {
	if a.WallMS < b.WallMS {
		return -1
	}
	if a.WallMS > b.WallMS {
		return 1
	}
	if a.Logical < b.Logical {
		return -1
	}
	if a.Logical > b.Logical {
		return 1
	}
	return 0
}

// Compare defines the strict total order over (WallMS, Logical, DeviceID).
func Compare(a HLC, aDev string, b HLC, bDev string) int {
	if c := CompareHLC(a, b); c != 0 {
		return c
	}
	return strings.Compare(aDev, bDev)
}

// Tick advances a local HLC against wall-clock nowMS.
// Returns ErrHLCOverflow if Logical saturates at 65,535 within the same ms.
func Tick(cur HLC, nowMS int64) (HLC, error) {
	if nowMS < 0 || nowMS > MaxHLCWallMS {
		return HLC{}, fmt.Errorf("%w: now_ms=%d out of range", ErrHLCOverflow, nowMS)
	}
	if err := cur.Validate(); err != nil {
		return HLC{}, err
	}
	if nowMS > cur.WallMS {
		return HLC{WallMS: nowMS, Logical: 0}, nil
	}
	if cur.Logical == MaxHLCLogical {
		return HLC{}, fmt.Errorf("%w: logical counter saturated at %d for wall_ms=%d", ErrHLCOverflow, MaxHLCLogical, cur.WallMS)
	}
	return HLC{WallMS: cur.WallMS, Logical: cur.Logical + 1}, nil
}

// Observe merges a validated remote HLC into local state using nowMS.
// Callers MUST enforce MaxClockDrift before calling Observe so future-skewed
// events cannot poison the fleet HLC.
func Observe(cur, remote HLC, nowMS int64) (HLC, error) {
	if err := cur.Validate(); err != nil {
		return HLC{}, err
	}
	if err := remote.Validate(); err != nil {
		return HLC{}, err
	}
	if nowMS < 0 || nowMS > MaxHLCWallMS {
		return HLC{}, fmt.Errorf("%w: now_ms=%d out of range", ErrHLCOverflow, nowMS)
	}

	maxWall := nowMS
	if cur.WallMS > maxWall {
		maxWall = cur.WallMS
	}
	if remote.WallMS > maxWall {
		maxWall = remote.WallMS
	}

	switch {
	case maxWall == cur.WallMS && maxWall == remote.WallMS:
		l := cur.Logical
		if remote.Logical > l {
			l = remote.Logical
		}
		if l == MaxHLCLogical {
			return HLC{}, fmt.Errorf("%w: logical counter saturated at wall_ms=%d", ErrHLCOverflow, maxWall)
		}
		return HLC{WallMS: maxWall, Logical: l + 1}, nil
	case maxWall == cur.WallMS:
		if cur.Logical == MaxHLCLogical {
			return HLC{}, fmt.Errorf("%w: logical counter saturated at wall_ms=%d", ErrHLCOverflow, maxWall)
		}
		return HLC{WallMS: maxWall, Logical: cur.Logical + 1}, nil
	case maxWall == remote.WallMS:
		if remote.Logical == MaxHLCLogical {
			return HLC{}, fmt.Errorf("%w: logical counter saturated at wall_ms=%d", ErrHLCOverflow, maxWall)
		}
		return HLC{WallMS: maxWall, Logical: remote.Logical + 1}, nil
	default:
		return HLC{WallMS: maxWall, Logical: 0}, nil
	}
}
