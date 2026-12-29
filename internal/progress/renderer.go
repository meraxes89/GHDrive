package progress

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/logx"
)

// Mode controls how Renderer outputs progress updates.
type Mode uint8

const (
	ModeOff     Mode = iota // --quiet, --no-progress, or --json
	ModeTTY                 // Multi-line ANSI redraw + optional hotkeys
	ModeOneLine             // Single-line TTY redraw (--stats-one-line)
	ModePlain               // Non-TTY periodic logx.Notice (--stats) + phase milestones
)

// KeyAction represents a micro-interactive hotkey action.
type KeyAction uint8

const (
	KeyNone KeyAction = iota
	KeyTogglePause
	KeyCycleVerbosity
	KeyToggleDetails
	KeyToggleHelp
	KeyCancel // q or Ctrl+C (0x03)
)

// LogHook is satisfied by *logx.Core.
type LogHook interface {
	PushPrimaryWriter(w io.Writer) (restore func())
	SetPrimaryLevel(l slog.Level)
}

// Options configures a Renderer.
type Options struct {
	Mode          Mode
	Out           io.Writer // Usually streams.Err (never stdout)
	InFD          uintptr   // Stdin FD for foreground TTY key reader
	OutFD         uintptr   // Stderr FD for GetSize / Windows VT100
	IsTTYIn       bool
	IsTTYErr      bool
	Color         bool          // False when NO_COLOR set or TERM=dumb
	UTF8          bool          // True on UTF-8 locales; false -> ASCII [===>---]
	Interactive   bool          // Enables hotkeys when IsTTYIn && IsTTYErr && foreground
	Interval      time.Duration // Default: 500ms (clamped [100ms, 10s])
	PlainInterval time.Duration // Non-TTY --stats interval (default: 1m; 0 = milestones only)
	MaxActiveRows int           // Default: 4
	LogCore       LogHook       // Satisfied by *logx.Core
	Logger        *slog.Logger  // Used for ModePlain periodic stats & milestones
	Pause         *PauseGate    // Optional pause/resume gate shared with S7
	OnCancel      func()        // Wired to S8 two-stage signal cancel trigger

	// Testability seams:
	Now       func() time.Time
	TermSize  func() (cols, rows int, ok bool)
	KeySource <-chan KeyAction
}

const (
	DefaultInterval      = 500 * time.Millisecond
	MinInterval          = 100 * time.Millisecond
	MaxInterval          = 10 * time.Second
	DefaultPlainInterval = 1 * time.Minute
	DefaultMaxActiveRows = 4
)

func mapKeyByte(b byte) KeyAction {
	switch b {
	case 'p', 'P':
		return KeyTogglePause
	case 'v', 'V':
		return KeyCycleVerbosity
	case 'd', 'D':
		return KeyToggleDetails
	case '?':
		return KeyToggleHelp
	case 'q', 'Q', 0x03:
		return KeyCancel
	default:
		return KeyNone
	}
}

// Renderer coordinates live progress rendering, log-above-bar redirection,
// non-TTY periodic logging, and optional micro-interactive TTY hotkeys.
type Renderer struct {
	opts Options

	startOnce sync.Once
	stopOnce  sync.Once

	renderMu      sync.Mutex
	tracker       *StatsTracker
	vtOK          bool
	color         bool
	oneLine       bool
	showHelp      bool
	stopping      bool
	lastLines     int
	lastPhase     string
	lastPlainAt   time.Time
	verbosityIdx  int
	startTime     time.Time
	restoreVT     func()
	restoreLog    func()
	stopResize    func()
	stopKeys      func()
	stopCh        chan struct{}
	tickerDone    chan struct{}
	keysDone      chan struct{}
	redrawPending chan struct{}
}

// New constructs a Renderer with sane defaults and clamped intervals.
func New(opts Options) *Renderer {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Logger == nil {
		opts.Logger = logx.Discard()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	} else if opts.Interval < MinInterval {
		opts.Interval = MinInterval
	} else if opts.Interval > MaxInterval {
		opts.Interval = MaxInterval
	}
	if opts.MaxActiveRows <= 0 {
		opts.MaxActiveRows = DefaultMaxActiveRows
	}
	if opts.TermSize == nil {
		fd := opts.OutFD
		opts.TermSize = func() (int, int, bool) {
			return getTermSize(fd)
		}
	}
	now := opts.Now()
	return &Renderer{
		opts:          opts,
		tracker:       NewStatsTracker(now),
		color:         opts.Color,
		oneLine:       opts.Mode == ModeOneLine,
		startTime:     now,
		lastPlainAt:   now,
		restoreVT:     func() {},
		restoreLog:    func() {},
		stopResize:    func() {},
		stopKeys:      func() {},
		redrawPending: make(chan struct{}, 1),
	}
}

// Start begins rendering and (if eligible) hooks logx.Core and starts the key listener.
// Idempotent.
func (r *Renderer) Start() {
	if r == nil || r.opts.Mode == ModeOff {
		return
	}
	r.startOnce.Do(func() {
		now := r.opts.Now()
		r.renderMu.Lock()
		r.startTime = now
		r.lastPlainAt = now
		r.tracker = NewStatsTracker(now)
		r.renderMu.Unlock()

		if r.opts.Mode == ModePlain {
			r.stopCh = make(chan struct{})
			r.tickerDone = make(chan struct{})
			go r.plainLoop()
			return
		}

		// TTY mode (ModeTTY or ModeOneLine).
		if r.opts.IsTTYErr {
			restoreVT, ok := enableVT(r.opts.OutFD)
			r.restoreVT = restoreVT
			r.vtOK = ok
			if !ok {
				// Windows legacy ConHost fallback: no ANSI, safe \r single-line.
				r.color = false
				r.oneLine = true
			}
		} else {
			r.vtOK = true
		}

		if r.opts.LogCore != nil {
			r.restoreLog = r.opts.LogCore.PushPrimaryWriter(&logBridgeWriter{r: r})
		}

		r.stopResize = watchResize(func() {
			select {
			case r.redrawPending <- struct{}{}:
			default:
			}
		})

		// Start interactive key controller if enabled or synthetic KeySource provided.
		var keyCh <-chan KeyAction
		if r.opts.KeySource != nil {
			keyCh = r.opts.KeySource
		} else if r.opts.Interactive && r.opts.IsTTYIn && r.opts.IsTTYErr {
			var stopK func()
			keyCh, stopK = startKeyReader(r.opts.InFD)
			if stopK != nil {
				r.stopKeys = stopK
			}
		}
		if keyCh != nil {
			r.keysDone = make(chan struct{})
			go r.keyLoop(keyCh)
		}

		r.stopCh = make(chan struct{})
		r.tickerDone = make(chan struct{})
		go r.ttyLoop()
	})
}

// Stop shuts down cleanly following the deadlock-free teardown order:
// 1. Stop key listener & restore stdin TTY
// 2. Stop resize watcher
// 3. Call logx restore() OUTSIDE renderMu
// 4. Stop & join ticker goroutine
// 5. Acquire renderMu, flush final summary frame with trailing newline, restore Windows VT
// Idempotent.
func (r *Renderer) Stop(final *Snapshot) {
	if r == nil || r.opts.Mode == ModeOff {
		return
	}
	r.stopOnce.Do(func() {
		// 1. Stop key listener (wait for keyLoop exit after stopKeys).
		r.stopKeys()
		if r.keysDone != nil && r.opts.KeySource == nil {
			<-r.keysDone
		}

		// 2. Stop resize watcher.
		r.stopResize()

		// 3. Restore logx primary writer OUTSIDE renderMu to prevent AB-BA deadlock.
		r.restoreLog()

		// 4. Stop & join ticker goroutine.
		if r.stopCh != nil {
			close(r.stopCh)
		}
		if r.tickerDone != nil {
			<-r.tickerDone
		}

		// 5. Flush final frame under renderMu and restore console mode.
		now := r.opts.Now()
		r.renderMu.Lock()
		if final != nil {
			r.tracker.Update(*final, now)
		}
		r.tracker.ClearAllItems()
		if r.opts.Mode == ModePlain {
			snap := r.tracker.Snapshot()
			r.renderMu.Unlock()
			if snap.Phase != "" {
				r.logPlainSummary(snap, now)
			}
			return
		}
		r.clearBlockLocked()
		r.renderFinalLocked(now)
		restoreVT := r.restoreVT
		r.renderMu.Unlock()
		restoreVT()
	})
}

// Update records a new aggregate snapshot.
func (r *Renderer) Update(s Snapshot) {
	if r == nil || r.opts.Mode == ModeOff {
		return
	}
	now := r.opts.Now()
	var logPhase bool
	var snap Snapshot

	r.renderMu.Lock()
	prevPhase := r.lastPhase
	r.tracker.Update(s, now)
	if s.Phase != "" && s.Phase != prevPhase {
		r.lastPhase = s.Phase
		if r.opts.Mode == ModePlain && isMilestonePhase(s.Phase) {
			logPhase = true
			snap = r.tracker.Snapshot()
			r.lastPlainAt = now
		}
	}
	r.renderMu.Unlock()

	if logPhase {
		r.logPlainSummary(snap, now)
	}
}

// SetItem upserts an active transfer row.
func (r *Renderer) SetItem(item ActiveItem) {
	if r == nil || r.opts.Mode == ModeOff {
		return
	}
	now := r.opts.Now()
	r.renderMu.Lock()
	r.tracker.SetItem(item, now)
	r.renderMu.Unlock()
}

// ClearItem removes an active transfer row deterministically.
func (r *Renderer) ClearItem(id string) {
	if r == nil || r.opts.Mode == ModeOff {
		return
	}
	r.renderMu.Lock()
	r.tracker.ClearItem(id)
	r.renderMu.Unlock()
}

// Notify prints a sanitized single-line message cleanly above the active progress block.
// Never calls back into logx.
func (r *Renderer) Notify(msg string) {
	if r == nil || r.opts.Mode == ModeOff || msg == "" {
		return
	}
	clean := logx.SanitizeDisplay(msg)
	if r.opts.Mode == ModePlain {
		r.opts.Logger.Log(context.Background(), logx.LevelNotice, clean)
		return
	}
	r.renderMu.Lock()
	r.clearBlockLocked()
	_, _ = io.WriteString(r.opts.Out, clean+"\n")
	r.drawLocked(r.opts.Now())
	r.renderMu.Unlock()
}

// logBridgeWriter implements io.Writer passed to logx.Core.PushPrimaryWriter.
// Contract: holds ONLY renderMu, NEVER calls back into logx, always ensures trailing '\n'.
type logBridgeWriter struct {
	r *Renderer
}

func (w *logBridgeWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.r.renderMu.Lock()
	defer w.r.renderMu.Unlock()

	w.r.clearBlockLocked()
	n, err := w.r.opts.Out.Write(p)
	if p[len(p)-1] != '\n' {
		_, _ = w.r.opts.Out.Write([]byte{'\n'})
	}
	w.r.drawLocked(w.r.opts.Now())
	return n, err
}

func (r *Renderer) ttyLoop() {
	defer close(r.tickerDone)
	ticker := time.NewTicker(r.opts.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.renderMu.Lock()
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
		case <-r.redrawPending:
			r.renderMu.Lock()
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
		}
	}
}

func (r *Renderer) plainLoop() {
	defer close(r.tickerDone)
	if r.opts.PlainInterval <= 0 {
		<-r.stopCh
		return
	}
	ticker := time.NewTicker(r.opts.PlainInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			now := r.opts.Now()
			r.renderMu.Lock()
			snap := r.tracker.Snapshot()
			r.lastPlainAt = now
			r.renderMu.Unlock()
			if snap.Phase != "" && snap.Phase != "done" {
				r.logPlainSummary(snap, now)
			}
		}
	}
}

var verbosityCycle = []slog.Level{logx.LevelNotice, slog.LevelInfo, slog.LevelDebug}

func (r *Renderer) keyLoop(ch <-chan KeyAction) {
	defer close(r.keysDone)
	for act := range ch {
		switch act {
		case KeyTogglePause:
			if r.opts.Pause != nil {
				paused := r.opts.Pause.Toggle()
				if paused {
					r.Notify("paused — finishing in-flight transfers ([p] to resume)")
				} else {
					r.Notify("resumed")
				}
			}
		case KeyCycleVerbosity:
			if r.opts.LogCore != nil {
				r.renderMu.Lock()
				r.verbosityIdx = (r.verbosityIdx + 1) % len(verbosityCycle)
				lvl := verbosityCycle[r.verbosityIdx]
				r.renderMu.Unlock()
				r.opts.LogCore.SetPrimaryLevel(lvl)
				r.Notify("log level set to " + logx.LevelString(lvl))
			}
		case KeyToggleDetails:
			r.renderMu.Lock()
			r.oneLine = !r.oneLine
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
		case KeyToggleHelp:
			r.renderMu.Lock()
			r.showHelp = !r.showHelp
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
		case KeyCancel:
			r.renderMu.Lock()
			r.stopping = true
			r.drawLocked(r.opts.Now())
			r.renderMu.Unlock()
			if r.opts.OnCancel != nil {
				r.opts.OnCancel()
			}
		}
	}
}

func (r *Renderer) clearBlockLocked() {
	if r.lastLines <= 0 {
		return
	}
	if !r.vtOK {
		_, _ = io.WriteString(r.opts.Out, "\r")
		r.lastLines = 0
		return
	}
	var b bytes.Buffer
	// Move up to top of previous block and clear each line down.
	for i := 0; i < r.lastLines; i++ {
		if i > 0 {
			b.WriteString("\x1b[1A")
		}
		b.WriteString("\r\x1b[2K")
	}
	_, _ = r.opts.Out.Write(b.Bytes())
	r.lastLines = 0
}

func (r *Renderer) drawLocked(now time.Time) {
	cols, rows, ok := r.opts.TermSize()
	if !ok {
		cols, rows = 80, 24
	}
	maxW := cols - 1
	if maxW < 10 {
		maxW = 10
	}

	if !r.vtOK {
		// Non-VT fallback: single \r line, zero ANSI escapes.
		line := r.buildOneLinePlain(now, maxW)
		fmt.Fprintf(r.opts.Out, "\r%-*s", maxW, line)
		r.lastLines = 1
		return
	}

	lines := r.buildLines(now, maxW, rows)
	r.clearBlockLocked()
	var b bytes.Buffer
	for i, ln := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(ln)
	}
	_, _ = r.opts.Out.Write(b.Bytes())
	r.lastLines = len(lines)
}

func (r *Renderer) renderFinalLocked(now time.Time) {
	cols, _, ok := r.opts.TermSize()
	if !ok {
		cols = 80
	}
	maxW := cols - 1
	if maxW < 10 {
		maxW = 10
	}
	snap := r.tracker.Snapshot()
	if snap.Phase == "" {
		return
	}
	elapsed := r.tracker.Elapsed(now)
	badge := fmt.Sprintf("[%s]", sanitizePhase(snap.Phase))
	msg := fmt.Sprintf("%s %s • %d files • wire %s • %s",
		badge,
		FormatBytes(snap.BytesDone),
		snap.FilesDone,
		FormatBytes(snap.BytesWire),
		FormatDuration(elapsed),
	)
	if snap.BytesDeduped > 0 {
		msg += " • dedup " + FormatBytes(snap.BytesDeduped)
	}
	if snap.ErrorsCount > 0 {
		msg += fmt.Sprintf(" • %d error(s)", snap.ErrorsCount)
	}
	msg = TruncateTail(logx.SanitizeDisplay(msg), maxW)
	if r.color && snap.ErrorsCount == 0 && snap.Phase == "done" {
		msg = style(true, ansiGreen, msg)
	} else if r.color && snap.ErrorsCount > 0 {
		msg = style(true, ansiRed, msg)
	}
	_, _ = io.WriteString(r.opts.Out, msg+"\n")
}

func (r *Renderer) badge(snap Snapshot) (plain string, ansi string) {
	switch {
	case r.stopping:
		return "[stopping]", ansiAmber
	case r.opts.Pause != nil && r.opts.Pause.IsPaused():
		return "[paused]", ansiAmber
	case snap.Phase == "done":
		return "[done]", ansiGreen
	default:
		p := sanitizePhase(snap.Phase)
		if p == "" {
			p = "work"
		}
		return "[" + p + "]", ansiCyan
	}
}

func (r *Renderer) buildLines(now time.Time, maxW, termRows int) []string {
	snap := r.tracker.Snapshot()
	badgePlain, badgeColor := r.badge(snap)
	pct, pctKnown := r.tracker.Percent()
	rate := r.tracker.SpeedBPS()
	eta, etaKnown := r.tracker.ETA()
	elapsed := r.tracker.Elapsed(now)

	// Ultra-narrow (<40 cols) or explicit one-line mode.
	if maxW < 40 || r.oneLine {
		return []string{r.buildOneLineStyled(badgePlain, badgeColor, snap, pct, pctKnown, rate, eta, etaKnown, maxW)}
	}

	// Narrow portrait Termux (40..79 cols).
	if maxW < 80 {
		return r.buildCompactLines(badgePlain, badgeColor, snap, pct, pctKnown, rate, eta, etaKnown, maxW, termRows)
	}

	// Standard TTY (>=80 cols).
	lines := make([]string, 0, 6)

	// Line 1: badge + bar + pct + bytes + speed + ETA
	rightParts := make([]string, 0, 4)
	if pctKnown {
		rightParts = append(rightParts, fmt.Sprintf("%3d%%", pct))
	}
	if snap.BytesTotal > 0 {
		rightParts = append(rightParts, fmt.Sprintf("%s / %s", FormatBytes(snap.BytesDone), FormatBytes(snap.BytesTotal)))
	} else {
		rightParts = append(rightParts, FormatBytes(snap.BytesDone))
	}
	if rate > 0 {
		rightParts = append(rightParts, FormatBytes(int64(rate))+"/s")
	}
	if etaKnown {
		rightParts = append(rightParts, "ETA "+FormatDuration(eta))
	}
	rightPlain := strings.Join(rightParts, "  ")
	badgeCol := fmt.Sprintf("%-10s", badgePlain)
	barW := maxW - StringWidth(badgeCol) - StringWidth(rightPlain) - 4
	if barW < 10 {
		barW = 10
	}
	if barW > 30 {
		barW = 30
	}
	bar := renderBar(barW, pct, pctKnown, r.opts.UTF8, r.color, badgeColor)
	line1Plain := badgeCol + " " + rightPlain
	if StringWidth(line1Plain)+barW+2 <= maxW {
		lines = append(lines, style(r.color, badgeColor, badgeCol)+" "+bar+"  "+rightPlain)
	} else {
		lines = append(lines, TruncateTail(logx.SanitizeDisplay(badgeCol+" "+rightPlain), maxW))
	}

	// Line 2: Files, wire, dedup, errors, elapsed
	meta := []string{}
	if snap.FilesTotal > 0 {
		meta = append(meta, fmt.Sprintf("Files: %d / %d", snap.FilesDone, snap.FilesTotal))
	} else {
		meta = append(meta, fmt.Sprintf("Files: %d", snap.FilesDone))
	}
	meta = append(meta, "wire "+FormatBytes(snap.BytesWire))
	if snap.BytesDeduped > 0 {
		meta = append(meta, "dedup "+FormatBytes(snap.BytesDeduped))
	}
	if snap.ErrorsCount > 0 {
		meta = append(meta, fmt.Sprintf("errors %d", snap.ErrorsCount))
	}
	meta = append(meta, "elapsed "+FormatDuration(elapsed))
	line2Plain := TruncateTail(logx.SanitizeDisplay(strings.Join(meta, "  •  ")), maxW)
	lines = append(lines, style(r.color, ansiDim, line2Plain))

	// Active transfer rows (capped by MaxActiveRows and termRows-6).
	activeCap := r.opts.MaxActiveRows
	if termRows > 0 {
		room := termRows - 6
		if room < 0 {
			room = 0
		}
		if room < activeCap {
			activeCap = room
		}
	}
	items := r.tracker.SortedActiveItems()
	if activeCap > 0 && len(items) > 0 {
		show := len(items)
		overflow := 0
		if show > activeCap {
			show = activeCap
			overflow = len(items) - show
		}
		for i := 0; i < show; i++ {
			it := items[i]
			prefix := "         "
			if i == 0 {
				prefix = "Active:  "
			}
			sizeStr := FormatBytes(it.BytesDone)
			if it.BytesTotal > 0 {
				sizeStr = fmt.Sprintf("%s / %s", FormatBytes(it.BytesDone), FormatBytes(it.BytesTotal))
			}
			suffix := " (" + sizeStr + ")"
			if i == show-1 && overflow > 0 {
				suffix += fmt.Sprintf("  (+%d more)", overflow)
			}
			labelMax := maxW - StringWidth(prefix) - StringWidth(suffix)
			if labelMax < 6 {
				labelMax = 6
			}
			label := TruncateMiddle(logx.SanitizeDisplay(it.Label), labelMax)
			rowPlain := TruncateTail(prefix+label+suffix, maxW)
			lines = append(lines, rowPlain)
		}
	}

	// Optional hint line.
	if r.showHelp {
		lvl := logx.LevelString(verbosityCycle[r.verbosityIdx])
		hint := fmt.Sprintf("keys: [p]ause  [v]erbosity:%s  [d]etails  [?]hide  [q]uit", lvl)
		hint = TruncateTail(hint, maxW)
		lines = append(lines, style(r.color, ansiDim, hint))
	}

	return lines
}

func (r *Renderer) buildCompactLines(badgePlain, badgeColor string, snap Snapshot, pct int, pctKnown bool, rate float64, eta time.Duration, etaKnown bool, maxW, termRows int) []string {
	lines := make([]string, 0, 4)

	parts := []string{}
	if pctKnown {
		parts = append(parts, fmt.Sprintf("%d%%", pct))
	}
	if snap.BytesTotal > 0 {
		parts = append(parts, FormatBytesCompact(snap.BytesDone)+"/"+FormatBytesCompact(snap.BytesTotal))
	} else {
		parts = append(parts, FormatBytesCompact(snap.BytesDone))
	}
	if rate > 0 {
		parts = append(parts, FormatBytesCompact(int64(rate))+"/s")
	}
	if etaKnown {
		parts = append(parts, FormatDuration(eta))
	}
	right := strings.Join(parts, " ")
	barW := maxW - StringWidth(badgePlain) - StringWidth(right) - 3
	if barW >= 6 {
		if barW > 14 {
			barW = 14
		}
		bar := renderBar(barW, pct, pctKnown, r.opts.UTF8, r.color, badgeColor)
		lines = append(lines, style(r.color, badgeColor, badgePlain)+" "+bar+" "+right)
	} else {
		lines = append(lines, TruncateTail(badgePlain+" "+right, maxW))
	}

	// Compact files line.
	fLine := fmt.Sprintf("Files %d", snap.FilesDone)
	if snap.FilesTotal > 0 {
		fLine = fmt.Sprintf("Files %d/%d", snap.FilesDone, snap.FilesTotal)
	}
	fLine += " • wire " + FormatBytesCompact(snap.BytesWire)
	if snap.BytesDeduped > 0 {
		fLine += " • dedup " + FormatBytesCompact(snap.BytesDeduped)
	}
	lines = append(lines, style(r.color, ansiDim, TruncateTail(fLine, maxW)))

	// Show at most 1 active row on narrow screens when height allows.
	if termRows >= 8 {
		items := r.tracker.SortedActiveItems()
		if len(items) > 0 {
			it := items[0]
			sizeStr := FormatBytesCompact(it.BytesDone)
			if it.BytesTotal > 0 {
				sizeStr += "/" + FormatBytesCompact(it.BytesTotal)
			}
			suffix := " (" + sizeStr + ")"
			labelMax := maxW - 4 - StringWidth(suffix)
			if labelMax < 6 {
				labelMax = 6
			}
			label := TruncateMiddle(logx.SanitizeDisplay(it.Label), labelMax)
			lines = append(lines, TruncateTail("  * "+label+suffix, maxW))
		}
	}
	return lines
}

func (r *Renderer) buildOneLineStyled(badgePlain, badgeColor string, snap Snapshot, pct int, pctKnown bool, rate float64, eta time.Duration, etaKnown bool, maxW int) string {
	parts := []string{badgePlain}
	if pctKnown {
		parts = append(parts, fmt.Sprintf("%d%%", pct))
	}
	if snap.BytesTotal > 0 && maxW >= 55 {
		parts = append(parts, FormatBytesCompact(snap.BytesDone)+"/"+FormatBytesCompact(snap.BytesTotal))
	}
	if rate > 0 {
		parts = append(parts, FormatBytesCompact(int64(rate))+"/s")
	}
	if etaKnown {
		parts = append(parts, "ETA "+FormatDuration(eta))
	}
	plain := TruncateTail(logx.SanitizeDisplay(strings.Join(parts, " ")), maxW)
	if r.color && strings.HasPrefix(plain, badgePlain) {
		return style(true, badgeColor, badgePlain) + plain[len(badgePlain):]
	}
	return plain
}

func (r *Renderer) buildOneLinePlain(now time.Time, maxW int) string {
	snap := r.tracker.Snapshot()
	badgePlain, _ := r.badge(snap)
	pct, pctKnown := r.tracker.Percent()
	rate := r.tracker.SpeedBPS()
	eta, etaKnown := r.tracker.ETA()
	parts := []string{badgePlain}
	if pctKnown {
		parts = append(parts, fmt.Sprintf("%d%%", pct))
	}
	parts = append(parts, FormatBytes(snap.BytesDone))
	if rate > 0 {
		parts = append(parts, FormatBytes(int64(rate))+"/s")
	}
	if etaKnown {
		parts = append(parts, "ETA "+FormatDuration(eta))
	}
	_ = now
	return TruncateTail(logx.SanitizeDisplay(strings.Join(parts, " ")), maxW)
}

func renderBar(width, pct int, known, utf8, color bool, fillColor string) string {
	if width <= 0 {
		return ""
	}
	if !known {
		if utf8 {
			return style(color, ansiDim, strings.Repeat("─", width))
		}
		return "[" + strings.Repeat("-", width-2) + "]"
	}
	if utf8 {
		filled := (width * pct) / 100
		if filled < 0 {
			filled = 0
		}
		if filled > width {
			filled = width
		}
		empty := width - filled
		return style(color, fillColor, strings.Repeat("━", filled)) +
			style(color, ansiDim, strings.Repeat("─", empty))
	}
	// ASCII fallback: [===>---]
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
	if snap.BytesDeduped > 0 {
		attrs = append(attrs, "dedup", snap.BytesDeduped)
	}
	if snap.ErrorsCount > 0 {
		attrs = append(attrs, "errors", snap.ErrorsCount)
	}
	r.opts.Logger.Log(context.Background(), logx.LevelNotice, "transfer progress", attrs...)
}

// Helper for callers to determine whether ANSI color should be enabled on stderr.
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

// DetectUTF8 returns true on UTF-8 locales (conservative default true on modern Unix/Windows terminals).
func DetectUTF8() bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := os.Getenv(k); v != "" {
			lv := strings.ToLower(v)
			return strings.Contains(lv, "utf-8") || strings.Contains(lv, "utf8")
		}
	}
	return true
}
