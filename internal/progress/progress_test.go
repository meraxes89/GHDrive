package progress

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/logx"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTeardownAndLogxNoDeadlock stresses 16 goroutines logging through logx.Core
// while Renderer ticks at 100ms and Stop() is invoked concurrently twice.
func TestTeardownAndLogxNoDeadlock(t *testing.T) {
	out := &syncBuffer{}
	core := logx.NewCore(logx.SinkConfig{
		Writer: out,
		Level:  logx.LevelNotice,
		Format: logx.DefaultFormat,
	})
	defer core.Close()
	logger := core.Logger()

	r := New(Options{
		Mode:     ModeTTY,
		Out:      out,
		IsTTYErr: false,
		Color:    true,
		UTF8:     true,
		Interval: 100 * time.Millisecond,
		LogCore:  core,
		Logger:   logger,
		TermSize: func() (int, int, bool) { return 90, 24, true },
	})
	r.Start()
	r.Update(Snapshot{Phase: "upload", BytesDone: 1024, BytesTotal: 4096, FilesDone: 1, FilesTotal: 4})

	var wg sync.WaitGroup
	stopLogs := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				select {
				case <-stopLogs:
					return
				default:
					logger.Log(context.Background(), logx.LevelNotice, "worker tick", "id", id, "seq", j)
					r.Update(Snapshot{Phase: "upload", BytesDone: int64((id+1)*100 + j), BytesTotal: 4096})
				}
			}
		}(i)
	}

	time.Sleep(120 * time.Millisecond)

	// Double concurrent Stop() must be idempotent and deadlock-free.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var swg sync.WaitGroup
		final := Snapshot{Phase: "done", BytesDone: 4096, BytesTotal: 4096, FilesDone: 4, FilesTotal: 4}
		for i := 0; i < 2; i++ {
			swg.Add(1)
			go func() {
				defer swg.Done()
				r.Stop(&final)
			}()
		}
		swg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected during concurrent Stop() and logx logging")
	}

	close(stopLogs)
	wg.Wait()

	// Original primary writer must be restored so post-Stop logs still land in out.
	before := len(out.String())
	logger.Log(context.Background(), logx.LevelNotice, "after stop sentinel")
	after := out.String()
	if len(after) <= before || !strings.Contains(after[before:], "after stop sentinel") {
		t.Fatalf("expected original logx writer restored after Stop(); got tail %q", after[before:])
	}
}

// TestANSIAndCJKWidthWrap ensures wide CJK/emoji + malicious control/bidi filenames
// never exceed cols-1 display columns, never leak raw controls/bidi, and never truncate ANSI.
func TestANSIAndCJKWidthWrap(t *testing.T) {
	out := &syncBuffer{}
	cols, rows := 42, 16
	r := New(Options{
		Mode:     ModeTTY,
		Out:      out,
		Color:    true,
		UTF8:     true,
		TermSize: func() (int, int, bool) { return cols, rows, true },
	})
	now := time.Unix(1000, 0)
	r.tracker.Update(Snapshot{
		Phase:        "upload",
		BytesDone:    50 * 1024 * 1024,
		BytesTotal:   100 * 1024 * 1024,
		BytesWire:    48 * 1024 * 1024,
		BytesDeduped: 2 * 1024 * 1024,
		FilesDone:    3,
		FilesTotal:   10,
	}, now)
	r.tracker.SetItem(ActiveItem{
		ID:         "cjk",
		Label:      "照片/旅行_2026_🇯🇵.jpg",
		BytesDone:  5 * 1024 * 1024,
		BytesTotal: 10 * 1024 * 1024,
		StartedAt:  now,
	}, now)
	r.tracker.SetItem(ActiveItem{
		ID:         "evil",
		Label:      "evil\x1b[31m\u202ename.bin",
		BytesDone:  1024,
		BytesTotal: 2048,
		StartedAt:  now.Add(time.Second),
	}, now)

	lines := r.buildLines(now, cols-1, rows)
	if len(lines) == 0 {
		t.Fatal("expected rendered lines")
	}
	for i, ln := range lines {
		plain := stripANSI(ln)
		if w := StringWidth(plain); w > cols-1 {
			t.Errorf("line %d exceeds maxW=%d (width=%d): %q", i, cols-1, w, plain)
		}
		if strings.ContainsRune(plain, '\u202e') {
			t.Errorf("line %d leaked bidi override rune: %q", i, plain)
		}
		// Ensure every ESC[...m sequence is properly terminated.
		if strings.Count(ln, "\x1b[") > strings.Count(ln, "m") {
			t.Errorf("line %d appears to have truncated ANSI sequence: %q", i, ln)
		}
		if strings.Contains(plain, "\x1b[31m") {
			t.Errorf("line %d leaked raw attacker ANSI: %q", i, plain)
		}
	}
}

func stripANSI(s string) string {
	var b strings.Builder
	inEsc := false
	for i := 0; i < len(s); i++ {
		if inEsc {
			if s[i] == 'm' {
				inEsc = false
			}
			continue
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			inEsc = true
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// TestPartialLineLogAndPlainPurity verifies partial log lines get '\n' before redraw
// and ModePlain never emits ANSI escapes or '\r'.
func TestPartialLineLogAndPlainPurity(t *testing.T) {
	out := &syncBuffer{}
	r := New(Options{
		Mode:     ModeTTY,
		Out:      out,
		Color:    false,
		UTF8:     false,
		TermSize: func() (int, int, bool) { return 80, 24, true },
	})
	bw := &logBridgeWriter{r: r}
	_, err := bw.Write([]byte("partial-no-newline"))
	if err != nil {
		t.Fatalf("write failed: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "partial-no-newline\r\n") {
		t.Fatalf("expected trailing CRLF after partial log write, got %q", got)
	}

	plainOut := &syncBuffer{}
	core := logx.NewCore(logx.SinkConfig{
		Writer: plainOut,
		Level:  logx.LevelNotice,
		Format: logx.DefaultFormat,
	})
	defer core.Close()
	rp := New(Options{
		Mode:          ModePlain,
		Out:           plainOut,
		PlainInterval: 0,
		Logger:        core.Logger(),
	})
	rp.Start()
	rp.Update(Snapshot{Phase: "sync", FilesDone: 1, BytesDone: 100})
	rp.Update(Snapshot{Phase: "done", FilesDone: 2, BytesDone: 200})
	rp.Stop(nil)

	ps := plainOut.String()
	if strings.Contains(ps, "\x1b") || strings.Contains(ps, "\r") {
		t.Fatalf("ModePlain must not emit ANSI or CR, got %q", ps)
	}
	if !strings.Contains(ps, "phase=sync") || !strings.Contains(ps, "phase=done") {
		t.Fatalf("expected sync and done milestones in ModePlain, got %q", ps)
	}
}

// TestMicroInteractiveKeys verifies pause toggle, verbosity cycling, details/help toggles, and cancel.
func TestMicroInteractiveKeys(t *testing.T) {
	out := &syncBuffer{}
	core := logx.NewCore(logx.SinkConfig{
		Writer: out,
		Level:  logx.LevelNotice,
		Format: logx.DefaultFormat,
	})
	defer core.Close()
	pause := NewPauseGate()
	keys := make(chan KeyAction, 8)
	var cancelled atomic.Int32

	r := New(Options{
		Mode:      ModeTTY,
		Out:       out,
		Color:     false,
		UTF8:      true,
		Interval:  100 * time.Millisecond,
		LogCore:   core,
		Pause:     pause,
		KeySource: keys,
		OnCancel:  func() { cancelled.Add(1) },
		TermSize:  func() (int, int, bool) { return 90, 24, true },
	})
	r.Start()

	keys <- KeyTogglePause
	keys <- KeyCycleVerbosity
	keys <- KeyToggleDetails
	keys <- KeyToggleHelp
	keys <- KeyCancel
	close(keys)

	time.Sleep(150 * time.Millisecond)
	r.Stop(nil)

	if !pause.IsPaused() {
		t.Error("expected PauseGate to be paused after KeyTogglePause")
	}
	if cancelled.Load() != 1 {
		t.Errorf("expected OnCancel called once, got %d", cancelled.Load())
	}
	if !r.oneLine {
		t.Error("expected KeyToggleDetails to switch to oneLine mode")
	}
	if !r.showHelp {
		t.Error("expected KeyToggleHelp to toggle help legend on")
	}
	if !r.stopping {
		t.Error("expected KeyCancel to set stopping badge")
	}
}

// TestPauseGateWaitAndCancel verifies PauseGate blocks while paused and unblocks on Resume or ctx cancel.
func TestPauseGateWaitAndCancel(t *testing.T) {
	g := NewPauseGate()
	g.Pause()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := g.Wait(ctx); err == nil {
		t.Fatal("expected context deadline while paused")
	}

	unblocked := make(chan error, 1)
	go func() {
		unblocked <- g.Wait(context.Background())
	}()
	time.Sleep(20 * time.Millisecond)
	g.Resume()
	select {
	case err := <-unblocked:
		if err != nil {
			t.Fatalf("expected nil after Resume, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("PauseGate.Wait did not unblock on Resume")
	}
}

// TestStatsClampAndOverflow verifies 99% clamp while active, 100% on done, and overflow-safe ETA.
func TestStatsClampAndOverflow(t *testing.T) {
	now := time.Unix(100, 0)
	tr := NewStatsTracker(now)
	tr.Update(Snapshot{Phase: "upload", BytesDone: 1000, BytesTotal: 1000}, now)
	if pct, ok := tr.Percent(); !ok || pct != 99 {
		t.Fatalf("expected 99%% clamp while phase!=done, got %d (%v)", pct, ok)
	}
	tr.Update(Snapshot{Phase: "done", BytesDone: 1000, BytesTotal: 1000}, now.Add(time.Second))
	if pct, ok := tr.Percent(); !ok || pct != 100 {
		t.Fatalf("expected 100%% when done, got %d (%v)", pct, ok)
	}

	// Tiny speed must cap ETA safely without int64 overflow.
	tr2 := NewStatsTracker(now)
	tr2.Update(Snapshot{Phase: "upload", BytesDone: 0, BytesTotal: 1 << 50, SpeedBPS: 1e-12}, now)
	eta, ok := tr2.ETA()
	if !ok || eta != 999*time.Hour {
		t.Fatalf("expected capped 999h ETA on tiny speed, got %v (%v)", eta, ok)
	}
}

// TestActiveRowDeterministicSortAndCap verifies (StartedAt, ID) ordering and overflow cap.
func TestActiveRowDeterministicSortAndCap(t *testing.T) {
	now := time.Unix(500, 0)
	r := New(Options{
		Mode:          ModeTTY,
		Color:         false,
		UTF8:          true,
		MaxActiveRows: 2,
		TermSize:      func() (int, int, bool) { return 100, 24, true },
	})
	r.tracker.Update(Snapshot{Phase: "upload", BytesDone: 10, BytesTotal: 100}, now)
	r.tracker.SetItem(ActiveItem{ID: "b", Label: "b.bin", StartedAt: now.Add(2 * time.Second)}, now)
	r.tracker.SetItem(ActiveItem{ID: "a", Label: "a.bin", StartedAt: now}, now)
	r.tracker.SetItem(ActiveItem{ID: "c", Label: "c.bin", StartedAt: now.Add(2 * time.Second)}, now)
	r.tracker.SetItem(ActiveItem{ID: "d", Label: "d.bin", StartedAt: now.Add(3 * time.Second)}, now)

	items := r.tracker.SortedActiveItems()
	if items[0].ID != "a" || items[1].ID != "b" || items[2].ID != "c" || items[3].ID != "d" {
		t.Fatalf("unexpected sort order: %+v", items)
	}
	lines := r.buildLines(now, 99, 24)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "(+2 more)") {
		t.Fatalf("expected (+2 more) overflow indicator, got:\n%s", joined)
	}
}

// TestPhaseTransitionResetsEWMA verifies fast local check reads (100 MiB/s)
// do not poison pull/push EWMA speed and ETA when transitioning phases.
func TestPhaseTransitionResetsEWMA(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := NewStatsTracker(now)
	// Check phase: 200 MiB over 2s = 100 MiB/s.
	tr.Update(Snapshot{Phase: "check", BytesDone: 0}, now)
	tr.Update(Snapshot{Phase: "check", BytesDone: 200 * 1024 * 1024}, now.Add(2*time.Second))
	if tr.SpeedBPS() < 50*1024*1024 {
		t.Fatalf("expected high check speed, got %f", tr.SpeedBPS())
	}

	// Transition to pull: 10 MiB over 2s = 5 MiB/s.
	tr.Update(Snapshot{Phase: "pull", BytesDone: 0, BytesTotal: 50 * 1024 * 1024}, now.Add(3*time.Second))
	tr.Update(Snapshot{Phase: "pull", BytesDone: 10 * 1024 * 1024, BytesTotal: 50 * 1024 * 1024}, now.Add(5*time.Second))
	got := tr.SpeedBPS()
	want := float64(5 * 1024 * 1024)
	if got > want*1.5 || got < want*0.5 {
		t.Fatalf("expected pull speed ~5 MiB/s after phase reset, got %.1f MiB/s", got/(1024*1024))
	}
}

// TestPhaseTransitionResetsFilesAndKeepsChecks ensures check-phase counts never
// leak into FilesDone/FilesTotal during pack/upload while Checks remains visible.
func TestPhaseTransitionResetsFilesAndKeepsChecks(t *testing.T) {
	now := time.Unix(2000, 0)
	tr := NewStatsTracker(now)
	tr.Update(Snapshot{
		Phase:       "check",
		FilesDone:   2728,
		FilesTotal:  2728,
		ChecksDone:  2728,
		ChecksTotal: 2728,
		BytesDone:   500 * 1024 * 1024,
	}, now)

	tr.Update(Snapshot{
		Phase:        "pack",
		FilesDone:    0,
		FilesTotal:   2200,
		BytesTotal:   42 * 1024 * 1024 * 1024,
		ChecksDone:   2728,
		ChecksTotal:  2728,
		FilesSkipped: 528,
	}, now.Add(time.Second))

	snap := tr.Snapshot()
	if snap.FilesDone != 0 || snap.FilesTotal != 2200 {
		t.Fatalf("expected FilesDone=0 FilesTotal=2200 after check->pack, got %d/%d", snap.FilesDone, snap.FilesTotal)
	}
	if snap.ChecksDone != 2728 || snap.ChecksTotal != 2728 || snap.FilesSkipped != 528 {
		t.Fatalf("expected checks/skipped preserved, got checks=%d/%d skipped=%d", snap.ChecksDone, snap.ChecksTotal, snap.FilesSkipped)
	}
}

// TestActiveItemRateAndRcloneLayout verifies per-item EWMA speed/ETA and the
// rclone-style standard & compact layouts.
func TestActiveItemRateAndRcloneLayout(t *testing.T) {
	now := time.Unix(3000, 0)
	r := New(Options{
		Mode:          ModeTTY,
		Color:         false,
		UTF8:          true,
		MaxActiveRows: 4,
		Now:           func() time.Time { return now.Add(5 * time.Second) },
		TermSize:      func() (int, int, bool) { return 100, 24, true },
	})
	r.tracker = NewStatsTracker(now)
	r.tracker.Update(Snapshot{
		Phase:        "pack",
		BytesDone:    9 * 1024 * 1024 * 1024,
		BytesTotal:   42 * 1024 * 1024 * 1024,
		BytesWire:    9 * 1024 * 1024 * 1024,
		FilesDone:    150,
		FilesTotal:   2200,
		ChecksDone:   2728,
		ChecksTotal:  2728,
		FilesSkipped: 528,
		SpeedBPS:     2 * 1024 * 1024,
	}, now.Add(5*time.Second))

	r.tracker.SetItem(ActiveItem{
		ID:         "pack:1",
		Label:      "Sonal_Wedding/IMG_0151.CR3",
		BytesDone:  0,
		BytesTotal: 64 * 1024 * 1024,
	}, now)
	r.tracker.SetItem(ActiveItem{
		ID:         "pack:1",
		Label:      "Sonal_Wedding/IMG_0151.CR3",
		BytesDone:  16 * 1024 * 1024,
		BytesTotal: 64 * 1024 * 1024,
	}, now.Add(4*time.Second))

	items := r.tracker.SortedActiveItems()
	if len(items) != 1 || items[0].RateBPS <= 0 || !items[0].ETAKnown {
		t.Fatalf("expected active item rate & ETA, got %+v", items)
	}

	std := strings.Join(r.buildLines(now.Add(5*time.Second), 99, 24), "\n")
	for _, want := range []string{"Transferred:", "Checks:", "Skipped 528", "Files:", "Elapsed time:", "Transferring:", "IMG_0151.CR3"} {
		if !strings.Contains(std, want) {
			t.Fatalf("standard layout missing %q:\n%s", want, std)
		}
	}

	compactLines := r.buildLines(now.Add(5*time.Second), 48, 20)
	for _, ln := range compactLines {
		if StringWidth(ln) > 48 {
			t.Fatalf("compact line exceeded width 48 (got %d): %q", StringWidth(ln), ln)
		}
	}
}

// TestRawModeUsesCRLF ensures multi-line TTY redraws emit \r\n between lines
// so raw-mode PTYs (OPOST disabled by key reader) never staircase or drift.
func TestRawModeUsesCRLF(t *testing.T) {
	out := &syncBuffer{}
	now := time.Unix(4000, 0)
	r := New(Options{
		Mode:     ModeTTY,
		Out:      out,
		Color:    false,
		UTF8:     true,
		Now:      func() time.Time { return now },
		TermSize: func() (int, int, bool) { return 100, 24, true },
	})
	r.vtOK = true
	r.tracker = NewStatsTracker(now)
	r.tracker.Update(Snapshot{
		Phase:       "pack",
		BytesDone:   10 * 1024 * 1024,
		BytesTotal:  100 * 1024 * 1024,
		FilesDone:   1,
		FilesTotal:  10,
		ChecksDone:  12,
		ChecksTotal: 12,
	}, now)
	r.renderMu.Lock()
	r.drawLocked(now)
	r.renderMu.Unlock()

	raw := out.String()
	if !strings.Contains(raw, "\r\n") {
		t.Fatalf("expected CRLF between TTY lines, got %q", raw)
	}
	// Ensure no bare \n (every \n must be preceded by \r).
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\n' && (i == 0 || raw[i-1] != '\r') {
			t.Fatalf("found bare LF at index %d in %q", i, raw)
		}
	}
}

// TestEighthBlockProgressBar verifies sub-character resolution shows progress
// even at <1% and preserves exact display column width across all fractions.
func TestEighthBlockProgressBar(t *testing.T) {
	barTiny := renderBar(36, 0.005, true, true, false, "")
	if !strings.ContainsAny(barTiny, "▏▎▍▌▋▊▉█") {
		t.Fatalf("expected visible sub-block sliver at 0.5%%, got %q", barTiny)
	}
	if StringWidth(barTiny) != 36 {
		t.Fatalf("expected width 36 at 0.5%%, got %d (%q)", StringWidth(barTiny), barTiny)
	}
	for _, f := range []float64{0, 0.001, 0.01, 0.125, 0.5, 0.999, 1.0} {
		b := renderBar(36, f, true, true, false, "")
		if StringWidth(b) != 36 {
			t.Fatalf("expected width 36 at frac=%v, got %d (%q)", f, StringWidth(b), b)
		}
	}
}

// TestCountModeBarAndItemsPerSec verifies BytesTotal==0 && FilesTotal>0 renders
// count-based percentage, items/s EWMA, and ETA without showing "0 B / 0 B".
func TestCountModeBarAndItemsPerSec(t *testing.T) {
	now := time.Unix(5000, 0)
	tr := NewStatsTracker(now)
	tr.Update(Snapshot{Phase: "sync", FilesDone: 0, FilesTotal: 100}, now)
	tr.Update(Snapshot{Phase: "sync", FilesDone: 50, FilesTotal: 100}, now.Add(2*time.Second))

	if !tr.CountMode() {
		t.Fatalf("expected CountMode() == true when BytesTotal==0 and FilesTotal>0")
	}
	pct, ok := tr.Percent()
	if !ok || pct != 50 {
		t.Fatalf("expected 50%% in count mode, got %d (%v)", pct, ok)
	}
	if tr.ItemsPerSec() <= 0 {
		t.Fatalf("expected positive items/s, got %f", tr.ItemsPerSec())
	}
	eta, etaOK := tr.ETA()
	if !etaOK || eta <= 0 {
		t.Fatalf("expected positive ETA in count mode, got %v (%v)", eta, etaOK)
	}

	r := New(Options{
		Mode:     ModeTTY,
		Color:    false,
		UTF8:     true,
		Now:      func() time.Time { return now.Add(2 * time.Second) },
		TermSize: func() (int, int, bool) { return 100, 24, true },
	})
	r.tracker = tr
	rendered := strings.Join(r.buildLines(now.Add(2*time.Second), 99, 24), "\n")
	if !strings.Contains(rendered, "50 / 100") || !strings.Contains(rendered, "50%") {
		t.Fatalf("expected count-mode line '50 / 100' and '50%%', got:\n%s", rendered)
	}
	if strings.Contains(rendered, "0 B / 0 B") {
		t.Fatalf("must not render '0 B / 0 B' in count mode:\n%s", rendered)
	}
}
