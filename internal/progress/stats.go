package progress

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Snapshot describes aggregate transfer progress at a point in time.
type Snapshot struct {
	Phase        string // "sync","scan","diff","pack","push","pull","upload","commit","verify","delete","done"
	BytesDone    int64  // Monotonic logical bytes completed
	BytesTotal   int64  // 0 if unknown (renders indeterminate bar)
	BytesWire    int64  // Actual encrypted transport bytes
	BytesDeduped int64  // Bytes avoided via dedup
	FilesDone    int
	FilesTotal   int
	ChecksDone   int
	ChecksTotal  int
	FilesSkipped int
	ErrorsCount  int
	SpeedBPS     float64 // Optional precomputed rate; 0 -> EWMA computes from BytesDone
	Message      string
	UpdatedAt    time.Time
}

// ActiveItem tracks one currently in-flight transfer row.
type ActiveItem struct {
	ID         string // Logical path or blob ID
	Label      string // Display path (sanitized before render)
	BytesDone  int64
	BytesTotal int64
	StartedAt  time.Time
	RateBPS    float64 // Computed EWMA speed for this in-flight item (read-only on output)
	ETA        time.Duration
	ETAKnown   bool
}

type itemTrack struct {
	item            ActiveItem
	lastSampleTime  time.Time
	lastSampleBytes int64
	lastSampleFiles int
	ewmaBPS         float64
	ewmaIPS         float64 // items/sec EWMA for count-based phases (sync, check --fast)
}

const (
	ewmaHalfLife  = 3 * time.Second
	ewmaMinSample = 200 * time.Millisecond
)

// StatsTracker maintains monotonic progress state, time-decayed EWMA speed,
// overflow-safe percent/ETA calculations, and deterministically sorted active items.
type StatsTracker struct {
	startTime time.Time
	snap      Snapshot

	lastSampleTime  time.Time
	lastSampleBytes int64
	lastSampleFiles int
	ewmaBPS         float64
	ewmaIPS         float64 // items/sec EWMA for count-based phases (sync, check --fast)

	active map[string]*itemTrack
}

// NewStatsTracker returns a StatsTracker anchored at start.
func NewStatsTracker(start time.Time) *StatsTracker {
	return &StatsTracker{
		startTime: start,
		active:    make(map[string]*itemTrack),
	}
}

func isPreTransferPhase(phase string) bool {
	switch phase {
	case "sync", "scan", "check":
		return true
	default:
		return false
	}
}

func isTransferPhase(phase string) bool {
	switch phase {
	case "push", "pull", "upload", "pack", "verify":
		return true
	default:
		return false
	}
}

// Update merges s into the tracker and advances the time-decayed EWMA estimator.
func (t *StatsTracker) Update(s Snapshot, now time.Time) {
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = now
	}
	if s.Phase != "" && s.Phase != t.snap.Phase {
		// Reset EWMA sliding windows & baselines across major phase transitions
		// (sync -> scan -> check -> transfer) so prior phase rates never poison ETA.
		if isPreTransferPhase(t.snap.Phase) && (isTransferPhase(s.Phase) || isPreTransferPhase(s.Phase)) {
			t.lastSampleTime = time.Time{}
			t.lastSampleBytes = 0
			t.lastSampleFiles = 0
			t.ewmaBPS = 0
			t.ewmaIPS = 0
			t.snap.BytesDone = 0
			t.snap.BytesTotal = 0
			t.snap.FilesDone = 0
			t.snap.FilesTotal = 0
			t.snap.SpeedBPS = 0
		}
		t.snap.Phase = s.Phase
	}
	if s.BytesDone >= t.snap.BytesDone {
		t.snap.BytesDone = s.BytesDone
	}
	if s.BytesTotal > 0 {
		t.snap.BytesTotal = s.BytesTotal
	}
	if s.BytesWire >= t.snap.BytesWire {
		t.snap.BytesWire = s.BytesWire
	}
	if s.BytesDeduped >= t.snap.BytesDeduped {
		t.snap.BytesDeduped = s.BytesDeduped
	}
	if s.FilesDone >= t.snap.FilesDone {
		t.snap.FilesDone = s.FilesDone
	}
	if s.FilesTotal > 0 {
		t.snap.FilesTotal = s.FilesTotal
	}
	if s.ChecksDone >= t.snap.ChecksDone {
		t.snap.ChecksDone = s.ChecksDone
	}
	if s.ChecksTotal > 0 {
		t.snap.ChecksTotal = s.ChecksTotal
	}
	if s.FilesSkipped >= t.snap.FilesSkipped {
		t.snap.FilesSkipped = s.FilesSkipped
	}
	if s.ErrorsCount >= t.snap.ErrorsCount {
		t.snap.ErrorsCount = s.ErrorsCount
	}
	if s.Message != "" {
		t.snap.Message = s.Message
	}
	if s.SpeedBPS > 0 {
		t.snap.SpeedBPS = s.SpeedBPS
	}
	t.snap.UpdatedAt = s.UpdatedAt

	// Update EWMA using time-decayed alpha so variable tick/event gaps behave consistently.
	if t.lastSampleTime.IsZero() {
		t.lastSampleTime = now
		t.lastSampleBytes = t.snap.BytesDone
		t.lastSampleFiles = t.snap.FilesDone
		return
	}
	dt := now.Sub(t.lastSampleTime)
	if dt < ewmaMinSample {
		return
	}
	alpha := 1.0 - math.Exp(-math.Ln2*dt.Seconds()/ewmaHalfLife.Seconds())
	dBytes := t.snap.BytesDone - t.lastSampleBytes
	if dBytes < 0 {
		dBytes = 0
	}
	instBPS := float64(dBytes) / dt.Seconds()
	if t.ewmaBPS <= 0 {
		t.ewmaBPS = instBPS
	} else {
		t.ewmaBPS = alpha*instBPS + (1.0-alpha)*t.ewmaBPS
	}
	dFiles := t.snap.FilesDone - t.lastSampleFiles
	if dFiles < 0 {
		dFiles = 0
	}
	instIPS := float64(dFiles) / dt.Seconds()
	if t.ewmaIPS <= 0 {
		t.ewmaIPS = instIPS
	} else {
		t.ewmaIPS = alpha*instIPS + (1.0-alpha)*t.ewmaIPS
	}
	t.lastSampleTime = now
	t.lastSampleBytes = t.snap.BytesDone
	t.lastSampleFiles = t.snap.FilesDone
}

// SetItem upserts an active transfer item, preserving its original StartedAt
// and maintaining a time-decayed EWMA transfer rate for per-item speed/ETA.
func (t *StatsTracker) SetItem(item ActiveItem, now time.Time) {
	if item.ID == "" {
		return
	}
	if item.Label == "" {
		item.Label = item.ID
	}
	tr, ok := t.active[item.ID]
	if !ok {
		if item.StartedAt.IsZero() {
			item.StartedAt = now
		}
		t.active[item.ID] = &itemTrack{
			item:            item,
			lastSampleTime:  now,
			lastSampleBytes: item.BytesDone,
		}
		return
	}
	if !tr.item.StartedAt.IsZero() {
		item.StartedAt = tr.item.StartedAt
	} else if item.StartedAt.IsZero() {
		item.StartedAt = now
	}
	if item.BytesDone < tr.item.BytesDone {
		item.BytesDone = tr.item.BytesDone
	}
	if item.BytesTotal <= 0 && tr.item.BytesTotal > 0 {
		item.BytesTotal = tr.item.BytesTotal
	}
	// Update per-item EWMA rate.
	dt := now.Sub(tr.lastSampleTime)
	if dt >= ewmaMinSample {
		dBytes := item.BytesDone - tr.lastSampleBytes
		if dBytes < 0 {
			dBytes = 0
		}
		inst := float64(dBytes) / dt.Seconds()
		alpha := 1.0 - math.Exp(-math.Ln2*dt.Seconds()/ewmaHalfLife.Seconds())
		if tr.ewmaBPS <= 0 {
			tr.ewmaBPS = inst
		} else {
			tr.ewmaBPS = alpha*inst + (1.0-alpha)*tr.ewmaBPS
		}
		tr.lastSampleTime = now
		tr.lastSampleBytes = item.BytesDone
	}
	item.RateBPS = tr.ewmaBPS
	if item.BytesTotal > 0 && item.BytesDone < item.BytesTotal && tr.ewmaBPS > 0 && !math.IsNaN(tr.ewmaBPS) && !math.IsInf(tr.ewmaBPS, 0) {
		secs := float64(item.BytesTotal-item.BytesDone) / tr.ewmaBPS
		if !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs > 0 {
			const maxSecs = float64(999 * 3600)
			if secs > maxSecs {
				item.ETA = 999 * time.Hour
			} else {
				item.ETA = time.Duration(secs * float64(time.Second))
			}
			item.ETAKnown = true
		}
	}
	tr.item = item
}

// ClearItem removes an active item deterministically.
func (t *StatsTracker) ClearItem(id string) {
	delete(t.active, id)
}

// ClearAllItems removes all active items (e.g. on phase done).
func (t *StatsTracker) ClearAllItems() {
	clear(t.active)
}

// Snapshot returns a copy of the current aggregate snapshot.
func (t *StatsTracker) Snapshot() Snapshot {
	return t.snap
}

// Elapsed returns wall-clock duration since Start.
func (t *StatsTracker) Elapsed(now time.Time) time.Duration {
	if t.startTime.IsZero() {
		return 0
	}
	d := now.Sub(t.startTime)
	if d < 0 {
		return 0
	}
	return d
}

// SpeedBPS returns the canonical rate: explicit SpeedBPS if provided, else EWMA.
func (t *StatsTracker) SpeedBPS() float64 {
	if t.snap.SpeedBPS > 0 {
		return t.snap.SpeedBPS
	}
	if t.ewmaBPS > 0 {
		return t.ewmaBPS
	}
	return 0
}

// CountMode returns true when progress is driven by item counts rather than byte totals
// (e.g. sync volume scans/event replay, check --fast / --size-only).
func (t *StatsTracker) CountMode() bool {
	return t.snap.BytesTotal <= 0 && t.snap.FilesTotal > 0
}

// ItemsPerSec returns the EWMA items/sec rate for count-based phases.
func (t *StatsTracker) ItemsPerSec() float64 {
	if t.ewmaIPS > 0 {
		return t.ewmaIPS
	}
	return 0
}

// Fraction returns a precise completion ratio in [0.0, 1.0] for sub-character bars.
func (t *StatsTracker) Fraction() (frac float64, known bool) {
	if t.snap.BytesTotal > 0 {
		frac = float64(t.snap.BytesDone) / float64(t.snap.BytesTotal)
	} else if t.snap.FilesTotal > 0 {
		frac = float64(t.snap.FilesDone) / float64(t.snap.FilesTotal)
	} else {
		return 0, false
	}
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	if t.snap.Phase != "done" && frac > 0.999 {
		frac = 0.999
	}
	return frac, true
}

// Percent returns an integer percentage in [0, 100].
// While Phase != "done", percentage is clamped to at most 99% to avoid the "100% freeze" illusion.
func (t *StatsTracker) Percent() (pct int, known bool) {
	var ratio float64
	var done, total int64
	if t.snap.BytesTotal > 0 {
		done, total = t.snap.BytesDone, t.snap.BytesTotal
	} else if t.snap.FilesTotal > 0 {
		done, total = int64(t.snap.FilesDone), int64(t.snap.FilesTotal)
	} else {
		return 0, false
	}
	ratio = float64(done) / float64(total)
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	pct = int(ratio * 100.0)
	if t.snap.Phase == "done" {
		if done >= total {
			return 100, true
		}
		return pct, true
	}
	if pct >= 100 {
		pct = 99
	}
	return pct, true
}

// ETA returns an overflow-safe estimated remaining duration.
func (t *StatsTracker) ETA() (time.Duration, bool) {
	var remaining, rate float64
	if t.snap.BytesTotal > 0 {
		if t.snap.BytesDone >= t.snap.BytesTotal {
			return 0, false
		}
		remaining = float64(t.snap.BytesTotal - t.snap.BytesDone)
		rate = t.SpeedBPS()
	} else if t.snap.FilesTotal > 0 {
		if t.snap.FilesDone >= t.snap.FilesTotal {
			return 0, false
		}
		remaining = float64(t.snap.FilesTotal - t.snap.FilesDone)
		rate = t.ItemsPerSec()
	} else {
		return 0, false
	}
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0, false
	}
	secs := remaining / rate
	if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
		return 0, false
	}
	// Cap at 999h to avoid time.Duration int64 overflow on tiny rates.
	const maxSecs = float64(999 * 3600)
	if secs > maxSecs {
		return 999 * time.Hour, true
	}
	return time.Duration(secs * float64(time.Second)), true
}

// SortedActiveItems returns active items deterministically ordered by (StartedAt, ID).
func (t *StatsTracker) SortedActiveItems() []ActiveItem {
	if len(t.active) == 0 {
		return nil
	}
	out := make([]ActiveItem, 0, len(t.active))
	for _, tr := range t.active {
		out = append(out, tr.item)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// FormatBytes formats n using binary IEC units (B, KiB, MiB, GiB, TiB, PiB).
func FormatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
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

// FormatBytesCompact formats n concisely for narrow Termux layouts (e.g. 312M, 1.2G).
func FormatBytesCompact(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 5; v /= unit {
		div *= unit
		exp++
	}
	val := float64(n) / float64(div)
	if val >= 100 {
		return fmt.Sprintf("%.0f%c", val, "KMGTPE"[exp])
	}
	return fmt.Sprintf("%.1f%c", val, "KMGTPE"[exp])
}

// FormatDuration formats a duration compactly (e.g. 12s, 4m05s, 2h15m).
func FormatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	return fmt.Sprintf("%dh%02dm", h, m)
}
