package progress

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/logx"
)

func (r *Renderer) logPlainSummary(snap Snapshot, now time.Time) {
	phase := sanitizePhase(snap.Phase)
	elapsed := r.tracker.Elapsed(now).Round(time.Millisecond)
	attrs := []any{
		"phase", phase,
		"files_done", snap.FilesDone,
		"bytes", snap.BytesDone,
		"wire", snap.BytesWire,
		"elapsed", elapsed.String(),
	}
	if snap.BytesTotal > 0 {
		attrs = append(attrs, "bytes_total", snap.BytesTotal)
	}
	if pct, ok := r.tracker.Percent(); ok {
		attrs = append(attrs, "pct", pct)
	}
	if rate := r.tracker.SpeedBPS(); rate > 0 {
		attrs = append(attrs, "rate_bps", int64(rate))
	}
	if eta, ok := r.tracker.ETA(); ok {
		attrs = append(attrs, "eta", eta.Round(time.Second).String())
	}
	if snap.FilesTotal > 0 {
		attrs = append(attrs, "files_total", snap.FilesTotal)
	}
	if snap.ChecksTotal > 0 {
		attrs = append(attrs, "checks", fmt.Sprintf("%d/%d", snap.ChecksDone, snap.ChecksTotal))
	}
	if snap.FilesSkipped > 0 {
		attrs = append(attrs, "skipped", snap.FilesSkipped)
	}
	if snap.BytesDeduped > 0 {
		attrs = append(attrs, "dedup", snap.BytesDeduped)
	}
	if snap.ErrorsCount > 0 {
		attrs = append(attrs, "errors", snap.ErrorsCount)
	}
	r.opts.Logger.Log(context.Background(), logx.LevelNotice, "transfer progress", attrs...)
}

// DetectColor reports whether ANSI color should be enabled on stderr.
func DetectColor(isTTY bool) bool {
	if !isTTY {
		return false
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	return true
}

// DetectUTF8 returns true on UTF-8 locales (conservative default true).
func DetectUTF8() bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := os.Getenv(k); v != "" {
			lv := strings.ToLower(v)
			return strings.Contains(lv, "utf-8") || strings.Contains(lv, "utf8")
		}
	}
	return true
}
