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

		if r.opts.IsTTYErr {
			restoreVT, ok := enableVT(r.opts.OutFD)
			r.restoreVT = restoreVT
			r.vtOK = ok
			if !ok {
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
		r.renderMu.Lock()
		r.drawLocked(r.opts.Now())
		r.renderMu.Unlock()
		go r.ttyLoop()
	})
}

// Stop shuts down cleanly following the deadlock-free teardown order.
func (r *Renderer) Stop(final *Snapshot) {
	if r == nil || r.opts.Mode == ModeOff {
		return
	}
	r.stopOnce.Do(func() {
		r.stopKeys()
		if r.keysDone != nil && r.opts.KeySource == nil {
			<-r.keysDone
		}
		r.stopResize()
		r.restoreLog()

		if r.stopCh != nil {
			close(r.stopCh)
		}
		if r.tickerDone != nil {
			<-r.tickerDone
		}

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
	_, _ = io.WriteString(r.opts.Out, "\r"+clean+"\r\n")
	r.drawLocked(r.opts.Now())
	r.renderMu.Unlock()
}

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
	normalized := bytes.ReplaceAll(bytes.TrimRight(p, "\r\n"), []byte("\n"), []byte("\r\n"))
	_, _ = w.r.opts.Out.Write([]byte{'\r'})
	_, err := w.r.opts.Out.Write(normalized)
	_, _ = w.r.opts.Out.Write([]byte("\r\n"))
	w.r.drawLocked(w.r.opts.Now())
	return len(p), err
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

func (r *Renderer) snapshotViewLocked(now time.Time) FrameView {
	pct, pctKnown := r.tracker.Percent()
	frac, _ := r.tracker.Fraction()
	eta, etaKnown := r.tracker.ETA()
	return FrameView{
		Snap:          r.tracker.Snapshot(),
		Items:         r.tracker.SortedActiveItems(),
		Percent:       pct,
		PercentKnown:  pctKnown,
		Fraction:      frac,
		SpeedBPS:      r.tracker.SpeedBPS(),
		ETA:           eta,
		ETAKnown:      etaKnown,
		Elapsed:       r.tracker.Elapsed(now),
		CountMode:     r.tracker.CountMode(),
		ItemsPerSec:   r.tracker.ItemsPerSec(),
		Stopping:      r.stopping,
		Paused:        r.opts.Pause != nil && r.opts.Pause.IsPaused(),
		OneLine:       r.oneLine,
		ShowHelp:      r.showHelp,
		Color:         r.color,
		UTF8:          r.opts.UTF8,
		MaxActiveRows: r.opts.MaxActiveRows,
		VerbosityName: logx.LevelString(verbosityCycle[r.verbosityIdx]),
	}
}

func (r *Renderer) buildLines(now time.Time, maxW, termRows int) []string {
	return renderFrame(r.snapshotViewLocked(now), maxW, termRows)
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

	view := r.snapshotViewLocked(now)
	if !r.vtOK {
		line := renderOneLinePlain(view, maxW)
		fmt.Fprintf(r.opts.Out, "\r%-*s", maxW, line)
		r.lastLines = 1
		return
	}

	lines := renderFrame(view, maxW, rows)
	r.clearBlockLocked()
	var b bytes.Buffer
	for i, ln := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteByte('\r')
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
	view := r.snapshotViewLocked(now)
	if view.Snap.Phase == "" {
		return
	}
	_, _ = io.WriteString(r.opts.Out, "\r"+renderFinalLine(view, maxW)+"\r\n")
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
