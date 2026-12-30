package engine

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
)

// CheckMode selects how CheckDiff compares local and remote files.
type CheckMode uint8

const (
	// CheckModeHash compares size + keyed BLAKE3-256 (default; requires HashKey).
	CheckModeHash CheckMode = iota
	// CheckModeFast compares size + mtime tolerance (0 creds needed).
	CheckModeFast
	// CheckModeSize compares file sizes only (0 creds needed).
	CheckModeSize
)

// CheckDiffOptions configures a local-vs-remote CheckDiff run.
type CheckDiffOptions struct {
	LocalRoot      string
	RemotePrefix   string
	Mode           CheckMode
	OneWay         bool // Omit remote-only files from MissingOnSrc
	NoIgnore       bool
	Checkers       int
	MtimeTolerance time.Duration
	HashKey        [32]byte // Required for CheckModeHash
	Filters        []FilterRule
	FilterConfig   *FilterConfig
	Now            func() time.Time
	PauseWait      func(context.Context) error
	OnProgress     func(ProgressEvent)
	Logger         *slog.Logger
}

// CheckReport summarizes deterministic comparison results between local and remote.
type CheckReport struct {
	Match        []string        `json:"match,omitempty"`
	Differ       []string        `json:"differ,omitempty"`
	MissingOnDst []string        `json:"missing_on_dst,omitempty"` // Local-only
	MissingOnSrc []string        `json:"missing_on_src,omitempty"` // Remote-only (omitted if --one-way)
	Errors       []TransferError `json:"errors,omitempty"`
	Duration     time.Duration   `json:"duration"`
}

// HasDiffs reports whether any file differs or is missing on either side.
func (r CheckReport) HasDiffs() bool {
	return len(r.Differ) > 0 || len(r.MissingOnDst) > 0 || len(r.MissingOnSrc) > 0
}

// CheckDiff compares LocalRoot against the S5 manifest Index under RemotePrefix
// using the shared Filter, ExcludeIfPresent, and concurrent CheckPool.
func CheckDiff(ctx context.Context, idx *manifest.Index, opts CheckDiffOptions) (CheckReport, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()
	var rep CheckReport

	if opts.LocalRoot == "" {
		return rep, fmt.Errorf("%w: empty LocalRoot", ErrInvalidConfig)
	}
	filter, err := resolveFilter(opts.Filters, opts.FilterConfig, start)
	if err != nil {
		return rep, err
	}

	prefix := normalizeRemotePrefix(opts.RemotePrefix)
	if opts.OnProgress != nil {
		opts.OnProgress(ProgressEvent{
			Time:    nowFn(),
			Phase:   "scan",
			Message: "scanning local files",
		})
	}
	scan, err := scanLocal(PushOptions{
		LocalRoot:    opts.LocalRoot,
		RemotePrefix: prefix,
		NoIgnore:     opts.NoIgnore,
	}, filter)
	if err != nil {
		return rep, err
	}
	if opts.OnProgress != nil {
		opts.OnProgress(ProgressEvent{
			Time:      nowFn(),
			Phase:     "scan",
			FilesDone: len(scan.Files),
			Message:   fmt.Sprintf("scanned %d local files", len(scan.Files)),
		})
	}
	rep.Errors = append(rep.Errors, scan.Errors...)

	allRemote, err := idx.Entries().ListAll(false)
	if err != nil {
		return rep, err
	}

	// Build remote map filtered by prefix, ExcludeIfPresent, and MatchMeta.
	remoteMap := make(map[string]manifest.FileEntry)
	excludedDirs := make(map[string]struct{})
	rootExcluded := false
	if markers := filter.Markers(); len(markers) > 0 {
		markerSet := make(map[string]struct{}, len(markers))
		for _, m := range markers {
			markerSet[m] = struct{}{}
		}
		for _, ent := range allRemote {
			if ent.Kind != manifest.KindFile {
				continue
			}
			parent, base := manifest.SplitParentName(ent.Path)
			if _, ok := markerSet[base]; !ok {
				continue
			}
			if parent == prefix || (prefix == "" && parent == "") {
				rootExcluded = true
			} else if prefix == "" || strings.HasPrefix(parent, prefix+"/") {
				excludedDirs[parent] = struct{}{}
			}
		}
	}

	for _, ent := range allRemote {
		if ent.Kind != manifest.KindFile {
			continue
		}
		if prefix != "" && ent.Path != prefix && !strings.HasPrefix(ent.Path, prefix+"/") {
			continue
		}
		if IsInExcludedDir(ent.Path, excludedDirs, rootExcluded) {
			continue
		}
		if !filter.MatchMeta(ent.Path, ent.Size, ent.ModTimeNS) {
			continue
		}
		remoteMap[ent.Path] = ent
	}

	seenRemote := make(map[string]struct{}, len(scan.Files))
	checkItems := make([]CheckItem, 0, len(scan.Files))
	var hashBytesTotal int64
	for _, sf := range scan.Files {
		ent, ok := remoteMap[sf.LogicalPath]
		if !ok {
			rep.MissingOnDst = append(rep.MissingOnDst, relDisplayPath(prefix, sf.LogicalPath))
			continue
		}
		seenRemote[sf.LogicalPath] = struct{}{}
		// Only count bytes that will actually be hashed in CheckModeHash.
		if opts.Mode == CheckModeHash && sf.Size == ent.Size && sf.Size > 0 {
			hashBytesTotal += sf.Size
		}
		checkItems = append(checkItems, CheckItem{
			LocalPath:   sf.LocalPath,
			LogicalPath: relDisplayPath(prefix, sf.LogicalPath),
			Remote:      ent,
			HasRemote:   true,
		})
	}

	if !opts.OneWay {
		for lp := range remoteMap {
			if _, seen := seenRemote[lp]; !seen {
				rep.MissingOnSrc = append(rep.MissingOnSrc, relDisplayPath(prefix, lp))
			}
		}
	}

	workers := opts.Checkers
	if workers <= 0 {
		workers = DetectDeviceProfile().CheckWorkers
	}
	cfg := CheckConfig{
		Direction:       CheckPush, // strictly read-only on local disk
		Workers:         workers,
		HashConcurrency: defaultHashConcurrency(workers),
		MtimeWindow:     opts.MtimeTolerance,
		HashKey:         opts.HashKey,
		BytesTotal:      hashBytesTotal,
		InitialMissing:  len(rep.MissingOnDst) + len(rep.MissingOnSrc),
		DryRun:          true,
		Overwrite:       true,
		PauseWait:       opts.PauseWait,
		OnProgress:      opts.OnProgress,
		Logger:          opts.Logger,
		Now:             nowFn,
	}
	switch opts.Mode {
	case CheckModeHash:
		cfg.ChecksumOnly = true
	case CheckModeSize:
		cfg.SizeOnly = true
	case CheckModeFast:
		cfg.NoHashFallback = true
	}

	outcomes := CheckPool(ctx, checkItems, cfg)
	for i, ci := range checkItems {
		out := outcomes[i]
		switch out.Decision {
		case DecisionSkipFast, DecisionSkipHash:
			rep.Match = append(rep.Match, ci.LogicalPath)
		case DecisionTransfer, DecisionSkipConflict:
			rep.Differ = append(rep.Differ, ci.LogicalPath)
		case DecisionError:
			rep.Errors = append(rep.Errors, TransferError{Op: "check", Path: ci.LogicalPath, Cause: out.Err})
		}
	}

	sort.Strings(rep.Match)
	sort.Strings(rep.Differ)
	sort.Strings(rep.MissingOnDst)
	sort.Strings(rep.MissingOnSrc)
	rep.Duration = nowFn().Sub(start)
	return rep, nil
}

func relDisplayPath(prefix, logical string) string {
	if prefix == "" {
		return logical
	}
	if logical == prefix {
		return filepath.Base(logical)
	}
	return strings.TrimPrefix(logical, prefix+"/")
}
