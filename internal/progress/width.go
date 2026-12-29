package progress

import (
	"strings"
	"unicode"

	"github.com/meraxes89/GHDrive/internal/logx"
)

// ANSI styling constants (only emitted when Color == true).
const (
	ansiReset = "\x1b[0m"
	ansiDim   = "\x1b[2m"
	ansiCyan  = "\x1b[36m"
	ansiGreen = "\x1b[32m"
	ansiAmber = "\x1b[33m"
	ansiRed   = "\x1b[31m"
)

// RuneWidth returns the terminal display column width of r (0, 1, or 2).
// Pure-Go helper using stdlib unicode tables (zero external deps).
func RuneWidth(r rune) int {
	if r == 0 || r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	switch {
	// Hangul Jamo init consonants
	case r >= 0x1100 && r <= 0x115f:
		return true
	// Miscellaneous technical / dingbats / emojis often rendered double-width
	case r >= 0x2329 && r <= 0x232a:
		return true
	// CJK Radicals Supplement .. Yi Radicals (excluding U+303F)
	case r >= 0x2e80 && r <= 0xa4cf && r != 0x303f:
		return true
	// Hangul Syllables
	case r >= 0xac00 && r <= 0xd7a3:
		return true
	// CJK Compatibility Ideographs
	case r >= 0xf900 && r <= 0xfaff:
		return true
	// Vertical forms / CJK Compatibility Forms
	case r >= 0xfe10 && r <= 0xfe19:
		return true
	case r >= 0xfe30 && r <= 0xfe6f:
		return true
	// Fullwidth ASCII & Punctuation / Halfwidth excluded
	case r >= 0xff00 && r <= 0xff60:
		return true
	case r >= 0xffe0 && r <= 0xffe6:
		return true
	// Regional Indicator Symbols (flags like 🇯🇵)
	case r >= 0x1f1e6 && r <= 0x1f1ff:
		return true
	// Emoji & Pictographs
	case r >= 0x1f300 && r <= 0x1faff:
		return true
	// CJK Unified Ideographs Extensions B–F
	case r >= 0x20000 && r <= 0x2fffd:
		return true
	case r >= 0x30000 && r <= 0x3fffd:
		return true
	default:
		return false
	}
}

// StringWidth returns the display column width of plain text s (after stripping/ignoring no ANSI).
func StringWidth(s string) int {
	w := 0
	for _, r := range s {
		w += RuneWidth(r)
	}
	return w
}

// SanitizeAndTruncate sanitizes control/bidi runes via logx.SanitizeDisplay
// and truncates plain text to at most maxCols display columns.
// Never slices inside a multi-byte rune or leaves a partial wide glyph.
func SanitizeAndTruncate(s string, maxCols int) string {
	clean := logx.SanitizeDisplay(s)
	return TruncateTail(clean, maxCols)
}

// TruncateTail truncates plain text s to at most maxCols display columns,
// appending "..." (ASCII, 3 cols) when truncated and maxCols > 3.
func TruncateTail(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if StringWidth(s) <= maxCols {
		return s
	}
	const ellipsis = "..."
	const ellipsisW = 3
	if maxCols <= ellipsisW {
		return takeCols(s, maxCols)
	}
	return takeCols(s, maxCols-ellipsisW) + ellipsis
}

// TruncateMiddle keeps the end (filename) visible when paths exceed maxCols.
func TruncateMiddle(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if StringWidth(s) <= maxCols {
		return s
	}
	const ellipsis = "..."
	const ellipsisW = 3
	if maxCols <= ellipsisW+2 {
		return TruncateTail(s, maxCols)
	}
	keep := maxCols - ellipsisW
	// Favor tail (basename) so users recognize the file.
	headCols := keep / 3
	tailCols := keep - headCols
	return takeCols(s, headCols) + ellipsis + takeTailCols(s, tailCols)
}

func takeCols(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if w+rw > maxCols {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String()
}

func takeTailCols(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	runes := []rune(s)
	w := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		rw := RuneWidth(runes[i])
		if w+rw > maxCols {
			break
		}
		w += rw
		start = i
	}
	return string(runes[start:])
}

// style wraps plain text s in ANSI code only when enabled is true.
func style(enabled bool, code, s string) string {
	if !enabled || code == "" || s == "" {
		return s
	}
	return code + s + ansiReset
}
