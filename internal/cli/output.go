package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	"github.com/meraxes89/GHDrive/internal/engine"
)

// sanitizeDisplay escapes ASCII/C1 control runes in untrusted filenames so they
// cannot inject ANSI escape sequences into a user's terminal.
func sanitizeDisplay(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.IsControl(r) {
			fmt.Fprintf(&b, "\\x%02x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 5; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeNDJSON(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

func writeJSONError(w io.Writer, err error, code int, kind string, retryable bool) {
	payload := struct {
		Error     string `json:"error"`
		Kind      string `json:"kind"`
		Code      int    `json:"code"`
		Retryable bool   `json:"retryable"`
	}{
		Error:     err.Error(),
		Kind:      kind,
		Code:      code,
		Retryable: retryable,
	}
	_ = writeNDJSON(w, payload)
}

// progressRenderer renders throttled progress updates to stderr (human) or as
// typed NDJSON envelopes to stdout (--json).
type progressRenderer struct {
	streams    IOStreams
	jsonMode   bool
	quiet      bool
	noProgress bool
	mu         sync.Mutex
}

func newProgressRenderer(s IOStreams, jsonMode, quiet, noProgress bool) *progressRenderer {
	return &progressRenderer{
		streams:    s,
		jsonMode:   jsonMode,
		quiet:      quiet,
		noProgress: noProgress,
	}
}

func (p *progressRenderer) OnProgress(ev engine.ProgressEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jsonMode {
		_ = writeNDJSON(p.streams.Out, map[string]any{
			"type":  "progress",
			"event": ev,
		})
		return
	}
	if p.quiet || p.noProgress {
		return
	}
	if p.streams.IsTTYErr {
		fmt.Fprintf(p.streams.Err, "\r%-10s %d files  %s done  %s wire   ",
			ev.Phase, ev.FilesDone, formatBytes(ev.BytesDone), formatBytes(ev.BytesWire))
		if ev.Phase == "done" {
			fmt.Fprintln(p.streams.Err)
		}
		return
	}
	if ev.Phase == "sync" || ev.Phase == "scan" || ev.Phase == "delete" || ev.Phase == "done" || ev.Err != "" {
		fmt.Fprintf(p.streams.Err, "[%s] %d files, %s logical, %s wire %s\n",
			ev.Phase, ev.FilesDone, formatBytes(ev.BytesDone), formatBytes(ev.BytesWire), ev.Message)
	}
}
