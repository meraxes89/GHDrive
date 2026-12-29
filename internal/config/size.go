package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// ParseSize parses a human-readable positive byte size.
// Supported formats:
//   - Raw integer bytes: "67108864"
//   - Binary units (base 1024, case-insensitive): KiB, MiB, GiB, K, M, G
//   - Decimal units (base 1000, case-insensitive): KB, MB, GB
//
// Rejects empty strings, zero, negative values, fractional values, unknown
// suffixes, and int64 overflows.
func ParseSize(s string) (int64, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, fmt.Errorf("%w: empty size string", ErrInvalidSize)
	}
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+") {
		return 0, fmt.Errorf("%w: %q must be a positive integer size", ErrInvalidSize, s)
	}

	// Split leading digits from optional unit suffix.
	split := 0
	for split < len(trimmed) && unicode.IsDigit(rune(trimmed[split])) {
		split++
	}
	if split == 0 {
		return 0, fmt.Errorf("%w: %q", ErrInvalidSize, s)
	}

	numStr := trimmed[:split]
	unitStr := strings.TrimSpace(trimmed[split:])

	n, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q: %v", ErrInvalidSize, s, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%w: %q must be greater than zero", ErrInvalidSize, s)
	}

	if unitStr == "" {
		return n, nil
	}

	var mult int64
	switch strings.ToLower(unitStr) {
	case "b":
		mult = 1
	case "k", "kib":
		mult = 1024
	case "m", "mib":
		mult = 1024 * 1024
	case "g", "gib":
		mult = 1024 * 1024 * 1024
	case "kb":
		mult = 1000
	case "mb":
		mult = 1000 * 1000
	case "gb":
		mult = 1000 * 1000 * 1000
	default:
		return 0, fmt.Errorf("%w: unknown unit %q in %q", ErrInvalidSize, unitStr, s)
	}

	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("%w: %q overflows int64", ErrInvalidSize, s)
	}
	return n * mult, nil
}
