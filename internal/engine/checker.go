package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/zeebo/blake3"
)

const (
	DefaultCheckWorkers = 4
	MaxCheckWorkers     = 32
	checkBufSize        = 128 * 1024
)

// CheckDirection controls whether local mtime healing is permitted.
type CheckDirection uint8

const (
	CheckPull CheckDirection = iota // Remote -> Local (allows best-effort Chtimes heal)
	CheckPush                       // Local -> Remote (strictly read-only on local disk)
)

// CheckDecision is the outcome of comparing one local file against one manifest entry.
type CheckDecision uint8

const (
	DecisionTransfer     CheckDecision = iota
	DecisionSkipFast                   // Matched size + mtime within window (or --size-only)
	DecisionSkipHash                   // Matched size + keyed BLAKE3 fallback (mtime differed)
	DecisionSkipConflict               // Local differs and Overwrite == false
	DecisionError                      // Containment / type / permission error
)

// CheckItem describes one local-vs-remote file pair for CheckPool.
type CheckItem struct {
	LocalPath   string
	LogicalPath string
	Remote      manifest.FileEntry
	HasRemote   bool
}

// CheckConfig configures the unified 3-tier Checker / CheckPool.
type CheckConfig struct {
	Direction       CheckDirection
	Workers         int           // Default: 4 (clamped [1, 32])
	HashConcurrency int           // Default: min(Workers, clamp(GOMAXPROCS, 1, 4))
	MtimeWindow     time.Duration // Effective window (explicit or probed)
	ChecksumOnly    bool
	SizeOnly        bool
	NoHashFallback  bool // Escape hatch: never fall back to hashing on mtime mismatch
	NoUpdateModtime bool // Escape hatch: skip os.Chtimes heal after DecisionSkipHash
	Overwrite       bool
	DryRun          bool
	HashKey         [32]byte
	BytesTotal      int64 // Optional exact total bytes expected to be hashed (0 -> count mode)
	InitialMissing  int   // Optional pre-known missing file count for live diff message
	PauseWait       func(context.Context) error
	OnProgress      func(ProgressEvent)
	Logger          *slog.Logger
	Now             func() time.Time

	// Testability seam for injecting os.Chtimes failures (defaults to os.Chtimes).
	Chtimes func(name string, atime, mtime time.Time) error
}

// CheckOutcome is the result written to a disjoint outcomes[idx] slot.
type CheckOutcome struct {
	Decision    CheckDecision
	MtimeHealed bool
	BytesHashed int64
	Err         error
}

var checkBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, checkBufSize)
		return &b
	},
}

func defaultHashConcurrency(workers int) int {
	if workers <= 4 {
		if workers < 2 {
			return 1
		}
		return 2
	}
	hc := clampInt(runtime.GOMAXPROCS(0), 2, 1, 4)
	if hc > workers {
		hc = workers
	}
	return hc
}

func absNanoDiff(a, b int64) int64 {
	d := a - b
	if d < 0 {
		return -d
	}
	return d
}

// CheckPool evaluates items concurrently across Workers goroutines with bounded
// content hashing (hashSem) and pooled 128 KiB buffers. Results are written
// exclusively to disjoint outcomes[idx] slots so order is 100% deterministic.
func CheckPool(ctx context.Context, items []CheckItem, cfg CheckConfig) []CheckOutcome {
	outcomes := make([]CheckOutcome, len(items))
	if len(items) == 0 {
		return outcomes
	}

	workers := clampInt(cfg.Workers, DefaultCheckWorkers, 1, MaxCheckWorkers)
	if workers > len(items) {
		workers = len(items)
	}
	hashConc := cfg.HashConcurrency
	if hashConc <= 0 {
		hashConc = defaultHashConcurrency(workers)
	}
	if cfg.Chtimes == nil {
		cfg.Chtimes = os.Chtimes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	hashSem := make(chan struct{}, hashConc)
	var checked atomic.Int64
	var bytesHashed atomic.Int64
	var matchCount atomic.Int64
	var differCount atomic.Int64
	var warnChtimesOnce sync.Once
	total := len(items)

	formatMsg := func() string {
		return fmt.Sprintf("match %d • differ %d • missing %d",
			matchCount.Load(), differCount.Load(), cfg.InitialMissing)
	}

	if cfg.OnProgress != nil {
		cfg.OnProgress(ProgressEvent{
			Time:        cfg.Now(),
			Phase:       "check",
			BytesDone:   0,
			BytesTotal:  cfg.BytesTotal,
			FilesDone:   0,
			FilesTotal:  total,
			ChecksDone:  0,
			ChecksTotal: total,
			Message:     formatMsg(),
		})
	}

	var onDelta func(it CheckItem, delta, fileDone int64, done bool)
	if cfg.OnProgress != nil {
		onDelta = func(it CheckItem, delta, fileDone int64, done bool) {
			bh := bytesHashed.Add(delta)
			if cfg.BytesTotal > 0 && bh > cfg.BytesTotal {
				bh = cfg.BytesTotal
			}
			state := "active"
			if done {
				state = "done"
			}
			cfg.OnProgress(ProgressEvent{
				Time:           cfg.Now(),
				Phase:          "check",
				LogicalPath:    it.LogicalPath,
				BytesDone:      bh,
				BytesTotal:     cfg.BytesTotal,
				FilesDone:      int(checked.Load()),
				FilesTotal:     total,
				ChecksDone:     int(checked.Load()),
				ChecksTotal:    total,
				ItemID:         it.LogicalPath,
				ItemState:      state,
				ItemBytesDone:  fileDone,
				ItemBytesTotal: it.Remote.Size,
				Message:        formatMsg(),
			})
		}
	}

	jobs := make(chan int, workers*2)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := pauseIfNeeded(ctx, cfg.PauseWait); err != nil {
					outcomes[idx] = CheckOutcome{Decision: DecisionError, Err: err}
					continue
				}
				it := items[idx]
				out := checkOne(ctx, it, cfg, hashSem, &warnChtimesOnce, onDelta)
				outcomes[idx] = out
				switch out.Decision {
				case DecisionSkipFast, DecisionSkipHash:
					matchCount.Add(1)
				case DecisionTransfer, DecisionSkipConflict:
					differCount.Add(1)
				}
				done := int(checked.Add(1))
				bh := bytesHashed.Load()
				if cfg.BytesTotal > 0 && bh > cfg.BytesTotal {
					bh = cfg.BytesTotal
				}
				if cfg.OnProgress != nil {
					cfg.OnProgress(ProgressEvent{
						Time:        cfg.Now(),
						Phase:       "check",
						LogicalPath: it.LogicalPath,
						BytesDone:   bh,
						BytesTotal:  cfg.BytesTotal,
						FilesDone:   done,
						FilesTotal:  total,
						ChecksDone:  done,
						ChecksTotal: total,
						ItemID:      it.LogicalPath,
						ItemState:   "done",
						Message:     formatMsg(),
					})
				}
			}
		}()
	}

dispatch:
	for i := range items {
		if ctx.Err() != nil {
			outcomes[i] = CheckOutcome{Decision: DecisionError, Err: ctx.Err()}
			continue
		}
		select {
		case jobs <- i:
		case <-ctx.Done():
			for j := i; j < len(items); j++ {
				outcomes[j] = CheckOutcome{Decision: DecisionError, Err: ctx.Err()}
			}
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	return outcomes
}

func checkOne(
	ctx context.Context,
	it CheckItem,
	cfg CheckConfig,
	hashSem chan struct{},
	warnChtimesOnce *sync.Once,
	onDelta ...func(CheckItem, int64, int64, bool),
) CheckOutcome {
	var deltaFn func(CheckItem, int64, int64, bool)
	if len(onDelta) > 0 {
		deltaFn = onDelta[0]
	}
	// Push with no remote entry must always upload.
	if cfg.Direction == CheckPush && !it.HasRemote {
		return CheckOutcome{Decision: DecisionTransfer}
	}

	info, err := os.Lstat(it.LocalPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CheckOutcome{Decision: DecisionTransfer}
		}
		return CheckOutcome{Decision: DecisionError, Err: err}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return CheckOutcome{
			Decision: DecisionError,
			Err:      fmt.Errorf("%w: symlink at %q", ErrSymlinkEscape, it.LogicalPath),
		}
	}
	if !info.Mode().IsRegular() {
		return CheckOutcome{
			Decision: DecisionError,
			Err:      fmt.Errorf("%w: non-regular local path %q", ErrTreeConflict, it.LogicalPath),
		}
	}

	// Empty remote & empty local always match.
	if it.Remote.Size == 0 && info.Size() == 0 {
		out := CheckOutcome{Decision: DecisionSkipFast}
		if cfg.Direction == CheckPull && !cfg.DryRun && cfg.Overwrite && !cfg.NoUpdateModtime && it.Remote.ModTimeNS > 0 {
			if absNanoDiff(info.ModTime().UnixNano(), it.Remote.ModTimeNS) > cfg.MtimeWindow.Nanoseconds() {
				out.MtimeHealed = healMtime(it.LocalPath, it.Remote.ModTimeNS, cfg, warnChtimesOnce)
			}
		}
		return out
	}

	// Tier 1: size mismatch.
	if info.Size() != it.Remote.Size {
		if cfg.Direction == CheckPull && !cfg.Overwrite {
			return CheckOutcome{Decision: DecisionSkipConflict}
		}
		return CheckOutcome{Decision: DecisionTransfer}
	}

	// Size matches: check --size-only.
	if cfg.SizeOnly && !cfg.ChecksumOnly {
		return CheckOutcome{Decision: DecisionSkipFast}
	}

	// Checksum-only mode skips mtime fast-path.
	if !cfg.ChecksumOnly {
		// Tier 2: mtime within window -> instant fast-path skip (0 disk reads).
		diff := absNanoDiff(info.ModTime().UnixNano(), it.Remote.ModTimeNS)
		if diff <= cfg.MtimeWindow.Nanoseconds() {
			return CheckOutcome{Decision: DecisionSkipFast}
		}
		if cfg.NoHashFallback {
			if cfg.Direction == CheckPull && !cfg.Overwrite {
				return CheckOutcome{Decision: DecisionSkipConflict}
			}
			return CheckOutcome{Decision: DecisionTransfer}
		}
	}

	// Tier 3: bounded streaming keyed-BLAKE3 hash check (ctx + pause aware).
	select {
	case hashSem <- struct{}{}:
		defer func() { <-hashSem }()
	case <-ctx.Done():
		return CheckOutcome{Decision: DecisionError, Err: ctx.Err()}
	}

	var tickFn func(delta, fileDone int64)
	if deltaFn != nil {
		tickFn = func(delta, fileDone int64) {
			deltaFn(it, delta, fileDone, false)
		}
	}
	gotHash, nBytes, herr := hashLocalFileCtx(ctx, it.LocalPath, cfg.HashKey, cfg.PauseWait, tickFn)
	if deltaFn != nil {
		deltaFn(it, 0, nBytes, true)
	}
	if herr != nil {
		if errors.Is(herr, os.ErrNotExist) || errors.Is(herr, ErrSourceMutated) {
			return CheckOutcome{Decision: DecisionTransfer, BytesHashed: nBytes}
		}
		return CheckOutcome{Decision: DecisionError, BytesHashed: nBytes, Err: herr}
	}

	if gotHash == it.Remote.ContentHash {
		out := CheckOutcome{Decision: DecisionSkipHash, BytesHashed: nBytes}
		// Heal local mtime best-effort ONLY on Pull when !DryRun && Overwrite && !NoUpdateModtime.
		if cfg.Direction == CheckPull && !cfg.DryRun && cfg.Overwrite && !cfg.NoUpdateModtime && it.Remote.ModTimeNS > 0 {
			out.MtimeHealed = healMtime(it.LocalPath, it.Remote.ModTimeNS, cfg, warnChtimesOnce)
		}
		return out
	}

	if cfg.Direction == CheckPull && !cfg.Overwrite {
		return CheckOutcome{Decision: DecisionSkipConflict, BytesHashed: nBytes}
	}
	return CheckOutcome{Decision: DecisionTransfer, BytesHashed: nBytes}
}

func healMtime(localPath string, modTimeNS int64, cfg CheckConfig, warnOnce *sync.Once) bool {
	mt := time.Unix(0, modTimeNS)
	if err := cfg.Chtimes(localPath, mt, mt); err != nil {
		warnOnce.Do(func() {
			cfg.Logger.Warn("failed to update local mtime after hash match (continuing)", "path", localPath, "err", err)
		})
		return false
	}
	return true
}

// hashLocalFileCtx streams localPath through keyed BLAKE3-256 using a pooled
// 128 KiB buffer, checking ctx.Done() and PauseWait between every read chunk,
// and optionally emits throttled intra-file byte deltas.
func hashLocalFileCtx(
	ctx context.Context,
	localPath string,
	hashKey [32]byte,
	pauseWait func(context.Context) error,
	onDelta ...func(delta, fileDone int64),
) ([32]byte, int64, error) {
	var tick func(delta, fileDone int64)
	if len(onDelta) > 0 {
		tick = onDelta[0]
	}
	f, err := os.Open(localPath)
	if err != nil {
		return [32]byte{}, 0, err
	}
	defer f.Close()

	before, err := f.Stat()
	if err != nil {
		return [32]byte{}, 0, err
	}

	h, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		return [32]byte{}, 0, err
	}

	bufPtr := checkBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer checkBufPool.Put(bufPtr)

	var total, pendingDelta int64
	var lastEmit time.Time
	flushTick := func() {
		if tick != nil && pendingDelta > 0 {
			tick(pendingDelta, total)
			pendingDelta = 0
			lastEmit = time.Now()
		}
	}
	for {
		if err := pauseIfNeeded(ctx, pauseWait); err != nil {
			flushTick()
			return [32]byte{}, total, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			total += int64(n)
			pendingDelta += int64(n)
			if tick != nil && time.Since(lastEmit) >= 100*time.Millisecond {
				flushTick()
			}
		}
		if rerr != nil {
			flushTick()
			if rerr == io.EOF {
				break
			}
			return [32]byte{}, total, rerr
		}
	}

	after, err := f.Stat()
	if err != nil {
		return [32]byte{}, total, err
	}
	if fileMutated(before, after) {
		return [32]byte{}, total, fmt.Errorf("%w: %s", ErrSourceMutated, localPath)
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return sum, total, nil
}
