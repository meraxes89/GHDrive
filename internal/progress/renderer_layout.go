package progress

import (
	"fmt"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/logx"
)

// FrameView is an immutable projection of tracker + renderer display state.
// Layout functions take a FrameView so rendering is pure, deterministic, and
// unit-testable with zero locks, TTYs, or I/O.
type FrameView struct {
	Snap          Snapshot
	Items         []ActiveItem
	Percent       int
	PercentKnown  bool
	Fraction      float64
	SpeedBPS      float64
	ETA           time.Duration
	ETAKnown      bool
	Elapsed       time.Duration
	CountMode     bool
	ItemsPerSec   float64
	Stopping      bool
	Paused        bool
	OneLine       bool
	ShowHelp      bool
	Color         bool
	UTF8          bool
	MaxActiveRows int
	VerbosityName string
}

func frameBadge(v FrameView) (plain string, ansi string) {
	switch {
	case v.Stopping:
		return "[stopping]", ansiAmber
	case v.Paused:
		return "[paused]", ansiAmber
	case v.Snap.Phase == "done":
		return "[done]", ansiGreen
	default:
		p := sanitizePhase(v.Snap.Phase)
		if p == "" {
			p = "work"
		}
		return "[" + p + "]", ansiCyan
	}
}

func renderFrame(v FrameView, maxW, termRows int) []string {
	badgePlain, badgeColor := frameBadge(v)

	if maxW < 40 || v.OneLine {
		return []string{renderOneLineStyled(v, badgePlain, badgeColor, maxW)}
	}
	if maxW < 80 {
		return renderCompactFrame(v, badgePlain, badgeColor, maxW, termRows)
	}

	snap := v.Snap
	lines := make([]string, 0, 10)
	isCheckPhase := snap.Phase == "check" || snap.Phase == "scan" || snap.Phase == "sync"

	label1 := "Transferred:"
	switch {
	case v.Stopping:
		label1 = "[stopping]"
	case v.Paused:
		label1 = "[paused]"
	case snap.Phase == "sync":
		label1 = "[sync]"
	case snap.Phase == "scan":
		label1 = "[scan]"
	case snap.Phase == "check":
		label1 = "Checking:"
	case snap.Phase == "done":
		label1 = "[done]"
	}
	labelCol := fmt.Sprintf("%-14s", label1)

	parts1 := make([]string, 0, 4)
	if v.CountMode {
		parts1 = append(parts1, fmt.Sprintf("%d / %d", snap.FilesDone, snap.FilesTotal))
	} else if snap.BytesTotal > 0 {
		parts1 = append(parts1, fmt.Sprintf("%s / %s", FormatBytes(snap.BytesDone), FormatBytes(snap.BytesTotal)))
	} else if snap.BytesDone > 0 {
		parts1 = append(parts1, FormatBytes(snap.BytesDone))
	} else if snap.FilesDone > 0 {
		parts1 = append(parts1, fmt.Sprintf("%d items", snap.FilesDone))
	} else {
		parts1 = append(parts1, "0 B")
	}
	if v.PercentKnown {
		parts1 = append(parts1, fmt.Sprintf("%d%%", v.Percent))
	}
	if v.CountMode && v.ItemsPerSec > 0 {
		parts1 = append(parts1, fmt.Sprintf("%.0f/s", v.ItemsPerSec))
	} else if v.SpeedBPS > 0 {
		parts1 = append(parts1, FormatBytes(int64(v.SpeedBPS))+"/s")
	}
	if v.ETAKnown {
		parts1 = append(parts1, "ETA "+FormatDuration(v.ETA))
	}
	line1Plain := TruncateTail(logx.SanitizeDisplay(labelCol+strings.Join(parts1, ", ")), maxW)
	if v.Color && strings.HasPrefix(line1Plain, labelCol) {
		lines = append(lines, style(true, badgeColor, labelCol)+line1Plain[len(labelCol):])
	} else {
		lines = append(lines, line1Plain)
	}

	barW := maxW - len(labelCol) - 2
	if barW > 36 {
		barW = 36
	}
	if barW >= 10 {
		bar := renderBar(barW, v.Fraction, v.PercentKnown, v.UTF8, v.Color, badgeColor)
		lines = append(lines, strings.Repeat(" ", len(labelCol))+bar)
	}

	if snap.ChecksTotal > 0 || snap.ChecksDone > 0 {
		chkParts := make([]string, 0, 3)
		if snap.ChecksTotal > 0 {
			chkPct := 0
			if snap.ChecksDone >= snap.ChecksTotal {
				chkPct = 100
			} else if snap.ChecksTotal > 0 {
				chkPct = (snap.ChecksDone * 100) / snap.ChecksTotal
			}
			chkParts = append(chkParts, fmt.Sprintf("%d / %d, %d%%", snap.ChecksDone, snap.ChecksTotal, chkPct))
		} else {
			chkParts = append(chkParts, fmt.Sprintf("%d", snap.ChecksDone))
		}
		if snap.FilesSkipped > 0 {
			chkParts = append(chkParts, fmt.Sprintf("Skipped %d", snap.FilesSkipped))
		}
		chkLine := TruncateTail(logx.SanitizeDisplay(fmt.Sprintf("%-14s%s", "Checks:", strings.Join(chkParts, ", "))), maxW)
		lines = append(lines, style(v.Color, ansiDim, chkLine))
	}

	meta := make([]string, 0, 4)
	if !isCheckPhase {
		if snap.FilesTotal > 0 {
			fpct := 0
			if snap.FilesDone >= snap.FilesTotal {
				fpct = 100
			} else {
				fpct = (snap.FilesDone * 100) / snap.FilesTotal
			}
			meta = append(meta, fmt.Sprintf("%d / %d, %d%%", snap.FilesDone, snap.FilesTotal, fpct))
		} else {
			meta = append(meta, fmt.Sprintf("%d", snap.FilesDone))
		}
	}
	if snap.BytesWire > 0 || !isCheckPhase {
		meta = append(meta, "wire "+FormatBytes(snap.BytesWire))
	}
	if snap.BytesDeduped > 0 {
		meta = append(meta, "dedup "+FormatBytes(snap.BytesDeduped))
	}
	if snap.ErrorsCount > 0 {
		meta = append(meta, fmt.Sprintf("errors %d", snap.ErrorsCount))
	}
	if snap.Message != "" {
		meta = append(meta, snap.Message)
	}
	if len(meta) > 0 {
		fLabel := "Files:"
		if isCheckPhase {
			fLabel = "Status:"
		}
		lineF := TruncateTail(logx.SanitizeDisplay(fmt.Sprintf("%-14s%s", fLabel, strings.Join(meta, "  •  "))), maxW)
		lines = append(lines, style(v.Color, ansiDim, lineF))
	}

	elapsedLine := TruncateTail(logx.SanitizeDisplay(fmt.Sprintf("%-14s%s", "Elapsed time:", FormatDuration(v.Elapsed))), maxW)
	lines = append(lines, style(v.Color, ansiDim, elapsedLine))

	activeCap := v.MaxActiveRows
	if termRows > 0 {
		room := termRows - len(lines) - 3
		if room < 0 {
			room = 0
		}
		if room < activeCap {
			activeCap = room
		}
	}
	if activeCap > 0 && len(v.Items) > 0 {
		lines = append(lines, style(v.Color, ansiDim, "Transferring:"))
		show := len(v.Items)
		overflow := 0
		if show > activeCap {
			show = activeCap
			overflow = len(v.Items) - show
		}
		for i := 0; i < show; i++ {
			it := v.Items[i]
			prefix := " * "
			statsParts := make([]string, 0, 3)
			if it.BytesTotal > 0 {
				ipct := int((float64(it.BytesDone) / float64(it.BytesTotal)) * 100.0)
				if ipct < 0 {
					ipct = 0
				}
				if ipct >= 100 {
					ipct = 99
				}
				statsParts = append(statsParts, fmt.Sprintf("%2d%% / %s", ipct, FormatBytes(it.BytesTotal)))
			} else {
				statsParts = append(statsParts, FormatBytes(it.BytesDone))
			}
			if it.RateBPS > 0 {
				statsParts = append(statsParts, FormatBytes(int64(it.RateBPS))+"/s")
			}
			if it.ETAKnown {
				statsParts = append(statsParts, FormatDuration(it.ETA))
			}
			suffix := ": " + strings.Join(statsParts, ", ")
			if i == show-1 && overflow > 0 {
				suffix += fmt.Sprintf(" (+%d more)", overflow)
			}
			labelMax := maxW - StringWidth(prefix) - StringWidth(suffix)
			if labelMax < 8 {
				labelMax = 8
			}
			label := TruncateMiddle(logx.SanitizeDisplay(it.Label), labelMax)
			lines = append(lines, TruncateTail(prefix+label+suffix, maxW))
		}
	}

	if v.ShowHelp {
		hint := fmt.Sprintf("keys: [p]ause  [v]erbosity:%s  [d]etails  [?]hide  [q]uit", v.VerbosityName)
		lines = append(lines, style(v.Color, ansiDim, TruncateTail(hint, maxW)))
	}

	return lines
}

func renderCompactFrame(v FrameView, badgePlain, badgeColor string, maxW, termRows int) []string {
	snap := v.Snap
	lines := make([]string, 0, 5)

	parts := make([]string, 0, 4)
	if v.PercentKnown {
		parts = append(parts, fmt.Sprintf("%d%%", v.Percent))
	}
	if v.CountMode {
		parts = append(parts, fmt.Sprintf("%d/%d", snap.FilesDone, snap.FilesTotal))
	} else if snap.BytesTotal > 0 {
		parts = append(parts, FormatBytesCompact(snap.BytesDone)+"/"+FormatBytesCompact(snap.BytesTotal))
	} else if snap.BytesDone > 0 {
		parts = append(parts, FormatBytesCompact(snap.BytesDone))
	} else if snap.FilesDone > 0 {
		parts = append(parts, fmt.Sprintf("%d", snap.FilesDone))
	}
	if v.CountMode && v.ItemsPerSec > 0 {
		parts = append(parts, fmt.Sprintf("%.0f/s", v.ItemsPerSec))
	} else if v.SpeedBPS > 0 {
		parts = append(parts, FormatBytesCompact(int64(v.SpeedBPS))+"/s")
	}
	if v.ETAKnown {
		parts = append(parts, FormatDuration(v.ETA))
	}
	right := strings.Join(parts, " ")
	line1Plain := TruncateTail(logx.SanitizeDisplay(badgePlain+" "+right), maxW)
	if v.Color && strings.HasPrefix(line1Plain, badgePlain) {
		lines = append(lines, style(true, badgeColor, badgePlain)+line1Plain[len(badgePlain):])
	} else {
		lines = append(lines, line1Plain)
	}

	barW := maxW
	if barW > 28 {
		barW = 28
	}
	if barW >= 8 {
		lines = append(lines, renderBar(barW, v.Fraction, v.PercentKnown, v.UTF8, v.Color, badgeColor))
	}

	if snap.ChecksTotal > 0 || snap.FilesSkipped > 0 {
		cParts := make([]string, 0, 3)
		if snap.ChecksTotal > 0 {
			cParts = append(cParts, fmt.Sprintf("Chk %d/%d", snap.ChecksDone, snap.ChecksTotal))
		}
		if snap.FilesSkipped > 0 {
			cParts = append(cParts, fmt.Sprintf("skip %d", snap.FilesSkipped))
		}
		cParts = append(cParts, FormatDuration(v.Elapsed))
		lines = append(lines, style(v.Color, ansiDim, TruncateTail(strings.Join(cParts, " • "), maxW)))
	}

	fLine := fmt.Sprintf("Files %d", snap.FilesDone)
	if snap.FilesTotal > 0 {
		fLine = fmt.Sprintf("Files %d/%d", snap.FilesDone, snap.FilesTotal)
	}
	fLine += " • w " + FormatBytesCompact(snap.BytesWire)
	if snap.BytesDeduped > 0 {
		fLine += " • dedup " + FormatBytesCompact(snap.BytesDeduped)
	}
	lines = append(lines, style(v.Color, ansiDim, TruncateTail(fLine, maxW)))

	if termRows >= 8 && len(v.Items) > 0 {
		it := v.Items[0]
		sParts := make([]string, 0, 3)
		if it.BytesTotal > 0 {
			ipct := int((float64(it.BytesDone) / float64(it.BytesTotal)) * 100.0)
			if ipct < 0 {
				ipct = 0
			}
			if ipct >= 100 {
				ipct = 99
			}
			sParts = append(sParts, fmt.Sprintf("%d%%", ipct))
		} else {
			sParts = append(sParts, FormatBytesCompact(it.BytesDone))
		}
		if it.RateBPS > 0 {
			sParts = append(sParts, FormatBytesCompact(int64(it.RateBPS))+"/s")
		}
		if it.ETAKnown {
			sParts = append(sParts, FormatDuration(it.ETA))
		}
		suffix := ": " + strings.Join(sParts, " ")
		labelMax := maxW - 3 - StringWidth(suffix)
		if labelMax < 6 {
			labelMax = 6
		}
		label := TruncateMiddle(logx.SanitizeDisplay(it.Label), labelMax)
		lines = append(lines, TruncateTail(" * "+label+suffix, maxW))
	}
	return lines
}

func renderOneLineStyled(v FrameView, badgePlain, badgeColor string, maxW int) string {
	parts := []string{badgePlain}
	if v.PercentKnown {
		parts = append(parts, fmt.Sprintf("%d%%", v.Percent))
	}
	if v.Snap.BytesTotal > 0 && maxW >= 55 {
		parts = append(parts, FormatBytesCompact(v.Snap.BytesDone)+"/"+FormatBytesCompact(v.Snap.BytesTotal))
	}
	if v.SpeedBPS > 0 {
		parts = append(parts, FormatBytesCompact(int64(v.SpeedBPS))+"/s")
	}
	if v.ETAKnown {
		parts = append(parts, "ETA "+FormatDuration(v.ETA))
	}
	plain := TruncateTail(logx.SanitizeDisplay(strings.Join(parts, " ")), maxW)
	if v.Color && strings.HasPrefix(plain, badgePlain) {
		return style(true, badgeColor, badgePlain) + plain[len(badgePlain):]
	}
	return plain
}

func renderOneLinePlain(v FrameView, maxW int) string {
	badgePlain, _ := frameBadge(v)
	parts := []string{badgePlain}
	if v.PercentKnown {
		parts = append(parts, fmt.Sprintf("%d%%", v.Percent))
	}
	parts = append(parts, FormatBytes(v.Snap.BytesDone))
	if v.SpeedBPS > 0 {
		parts = append(parts, FormatBytes(int64(v.SpeedBPS))+"/s")
	}
	if v.ETAKnown {
		parts = append(parts, "ETA "+FormatDuration(v.ETA))
	}
	return TruncateTail(logx.SanitizeDisplay(strings.Join(parts, " ")), maxW)
}

func renderFinalLine(v FrameView, maxW int) string {
	snap := v.Snap
	badge := fmt.Sprintf("[%s]", sanitizePhase(snap.Phase))
	msg := fmt.Sprintf("%s %s • %d files • wire %s • %s",
		badge,
		FormatBytes(snap.BytesDone),
		snap.FilesDone,
		FormatBytes(snap.BytesWire),
		FormatDuration(v.Elapsed),
	)
	if snap.FilesTotal > 0 {
		msg = fmt.Sprintf("%s %s • %d/%d files • wire %s • %s",
			badge,
			FormatBytes(snap.BytesDone),
			snap.FilesDone,
			snap.FilesTotal,
			FormatBytes(snap.BytesWire),
			FormatDuration(v.Elapsed),
		)
	}
	if snap.ChecksTotal > 0 {
		msg += fmt.Sprintf(" • checks %d/%d", snap.ChecksDone, snap.ChecksTotal)
	}
	if snap.FilesSkipped > 0 {
		msg += fmt.Sprintf(" • skipped %d", snap.FilesSkipped)
	}
	if snap.BytesDeduped > 0 {
		msg += " • dedup " + FormatBytes(snap.BytesDeduped)
	}
	if snap.ErrorsCount > 0 {
		msg += fmt.Sprintf(" • %d error(s)", snap.ErrorsCount)
	}
	msg = TruncateTail(logx.SanitizeDisplay(msg), maxW)
	if v.Color && snap.ErrorsCount == 0 && snap.Phase == "done" {
		msg = style(true, ansiGreen, msg)
	} else if v.Color && snap.ErrorsCount > 0 {
		msg = style(true, ansiRed, msg)
	}
	return msg
}

var partialBlocks = [...]string{"", "▏", "▎", "▍", "▌", "▋", "▊", "▉"}

// renderBar renders a smooth 1/8th-block UTF-8 bar with pure ASCII fallback.
func renderBar(width int, frac float64, known, utf8, color bool, fillColor string) string {
	if width <= 0 {
		return ""
	}
	if !known {
		if utf8 {
			return style(color, ansiDim, strings.Repeat("─", width))
		}
		return "[" + strings.Repeat("-", width-2) + "]"
	}
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	if utf8 {
		totalEighths := int(frac*float64(width)*8.0 + 0.5)
		if frac > 0 && totalEighths == 0 {
			totalEighths = 1
		}
		maxEighths := width * 8
		if totalEighths > maxEighths {
			totalEighths = maxEighths
		}
		full := totalEighths / 8
		rem := totalEighths % 8
		var filledStr string
		if full > 0 {
			filledStr = strings.Repeat("█", full)
		}
		empty := width - full
		if rem > 0 {
			filledStr += partialBlocks[rem]
			empty--
		}
		if empty < 0 {
			empty = 0
		}
		return style(color, fillColor, filledStr) +
			style(color, ansiDim, strings.Repeat("─", empty))
	}
	pct := int(frac * 100.0)
	inner := width - 2
	if inner < 1 {
		inner = 1
	}
	filled := (inner * pct) / 100
	if filled < 0 {
		filled = 0
	}
	if filled > inner {
		filled = inner
	}
	if filled == inner {
		return "[" + strings.Repeat("=", inner) + "]"
	}
	if filled == 0 {
		return "[" + strings.Repeat("-", inner) + "]"
	}
	return "[" + strings.Repeat("=", filled-1) + ">" + strings.Repeat("-", inner-filled) + "]"
}

func isMilestonePhase(phase string) bool {
	switch phase {
	case "sync", "scan", "delete", "done":
		return true
	default:
		return false
	}
}

func sanitizePhase(phase string) string {
	return logx.SanitizeDisplay(phase)
}
