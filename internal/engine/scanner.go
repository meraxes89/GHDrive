package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/zeebo/blake3"
)

// ScannedFile represents one local regular file discovered by scanLocal.
type ScannedFile struct {
	LocalPath   string
	LogicalPath string
	Size        int64
	Mode        uint32
	ModTimeNS   int64
}

// ScanResult holds discovered files, empty dirs, skipped-excluded paths, and error flag.
type ScanResult struct {
	Files         []ScannedFile
	EmptyDirs     []string
	ExcludedPaths map[string]struct{}
	ExcludedDirs  map[string]struct{}
	RootExcluded  bool
	HasScanError  bool
	Warnings      []string
	Errors        []TransferError
}

func hasExcludeMarker(dirAbs string, markers []string) bool {
	for _, m := range markers {
		info, err := os.Lstat(filepath.Join(dirAbs, m))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func scanLocal(opts PushOptions, filter *Filter) (ScanResult, error) {
	var res ScanResult
	res.ExcludedPaths = make(map[string]struct{})
	res.ExcludedDirs = make(map[string]struct{})

	rootAbs, err := filepath.Abs(opts.LocalRoot)
	if err != nil {
		return res, err
	}
	rootInfo, err := os.Lstat(rootAbs)
	if err != nil {
		return res, err
	}

	prefix := normalizeRemotePrefix(opts.RemotePrefix)

	// Single-file upload.
	if rootInfo.Mode().IsRegular() {
		logical := prefix
		if logical == "" || strings.HasSuffix(opts.RemotePrefix, "/") {
			logical = joinLogical(prefix, filepath.Base(rootAbs))
		}
		if err := manifest.ValidateLogicalPath(logical); err != nil {
			res.HasScanError = true
			res.Errors = append(res.Errors, TransferError{Op: "scan", Path: logical, Cause: err})
			return res, nil
		}
		if opts.Backup.IsInBackupDir(logical) {
			res.ExcludedPaths[logical] = struct{}{}
			return res, nil
		}
		if !filter.MatchMeta(logical, rootInfo.Size(), rootInfo.ModTime().UnixNano()) {
			res.ExcludedPaths[logical] = struct{}{}
			return res, nil
		}
		res.Files = append(res.Files, ScannedFile{
			LocalPath:   rootAbs,
			LogicalPath: logical,
			Size:        rootInfo.Size(),
			Mode:        uint32(rootInfo.Mode().Perm()),
			ModTimeNS:   rootInfo.ModTime().UnixNano(),
		})
		return res, nil
	}

	if !rootInfo.IsDir() {
		return res, fmt.Errorf("%w: LocalRoot %q is not a regular file or directory", ErrInvalidConfig, rootAbs)
	}

	markers := filter.Markers()
	if len(markers) > 0 && hasExcludeMarker(rootAbs, markers) {
		res.RootExcluded = true
		return res, nil
	}

	var ignoreMatcher *config.IgnoreMatcher
	if !opts.NoIgnore {
		igPath := filepath.Join(rootAbs, ".ghdriveignore")
		if _, statErr := os.Stat(igPath); statErr == nil {
			m, loadErr := config.LoadIgnoreFile(igPath)
			if loadErr != nil {
				res.HasScanError = true
				res.Warnings = append(res.Warnings, fmt.Sprintf("failed to load .ghdriveignore: %v", loadErr))
			} else {
				ignoreMatcher = m
			}
		}
	}

	dirHasChild := make(map[string]bool)

	walkErr := filepath.WalkDir(rootAbs, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			res.HasScanError = true
			res.Errors = append(res.Errors, TransferError{Op: "scan", Path: p, Cause: werr})
			return nil
		}
		if p == rootAbs {
			return nil
		}
		relFS, err := filepath.Rel(rootAbs, p)
		if err != nil {
			res.HasScanError = true
			res.Errors = append(res.Errors, TransferError{Op: "scan", Path: p, Cause: err})
			return nil
		}
		relPOSIX := filepath.ToSlash(relFS)
		logical := joinLogical(prefix, relPOSIX)

		typ := d.Type()
		if typ&os.ModeSymlink != 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("skipping symlink %q", relPOSIX))
			return nil
		}
		if !typ.IsDir() && !typ.IsRegular() {
			res.Warnings = append(res.Warnings, fmt.Sprintf("skipping special file %q", relPOSIX))
			return nil
		}

		if err := manifest.ValidateLogicalPath(logical); err != nil {
			res.HasScanError = true
			res.Errors = append(res.Errors, TransferError{Op: "scan", Path: relPOSIX, Cause: err})
			if typ.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if ignoreMatcher != nil && ignoreMatcher.Match(relPOSIX, typ.IsDir()) {
			res.ExcludedPaths[logical] = struct{}{}
			if typ.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if typ.IsDir() {
			if opts.Backup.IsInBackupDir(logical) {
				res.ExcludedDirs[logical] = struct{}{}
				return filepath.SkipDir
			}
			if len(markers) > 0 && hasExcludeMarker(p, markers) {
				res.ExcludedDirs[logical] = struct{}{}
				return filepath.SkipDir
			}
			dirHasChild[logical] = dirHasChild[logical]
			parent, _ := manifest.SplitParentName(logical)
			if parent != "" {
				dirHasChild[parent] = true
			}
			return nil
		}

		if opts.Backup.IsInBackupDir(logical) {
			res.ExcludedPaths[logical] = struct{}{}
			return nil
		}

		info, err := d.Info()
		if err != nil {
			res.HasScanError = true
			res.Errors = append(res.Errors, TransferError{Op: "scan", Path: logical, Cause: err})
			return nil
		}
		if !filter.MatchMeta(logical, info.Size(), info.ModTime().UnixNano()) {
			res.ExcludedPaths[logical] = struct{}{}
			return nil
		}
		parent, _ := manifest.SplitParentName(logical)
		if parent != "" {
			dirHasChild[parent] = true
		}
		res.Files = append(res.Files, ScannedFile{
			LocalPath:   p,
			LogicalPath: logical,
			Size:        info.Size(),
			Mode:        uint32(info.Mode().Perm()),
			ModTimeNS:   info.ModTime().UnixNano(),
		})
		return nil
	})
	if walkErr != nil {
		return res, walkErr
	}

	if opts.CreateEmptyDirs {
		for d, hasChild := range dirHasChild {
			if !hasChild {
				res.EmptyDirs = append(res.EmptyDirs, d)
			}
		}
	}
	return res, nil
}

func normalizeRemotePrefix(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return path.Clean(p)
}

func joinLogical(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	if rel == "" {
		return prefix
	}
	return prefix + "/" + rel
}

// shouldSkipPush checks whether a scanned file matches the existing remote manifest entry.
func shouldSkipPush(sf ScannedFile, remote manifest.FileEntry, hashKey [32]byte, opts PushOptions) (bool, error) {
	if remote.Kind != manifest.KindFile {
		return false, nil
	}
	if opts.ChecksumDiff {
		h, _, err := hashLocalFile(sf.LocalPath, hashKey)
		if err != nil {
			return false, err
		}
		return h == remote.ContentHash && sf.Size == remote.Size, nil
	}
	if sf.Size != remote.Size {
		return false, nil
	}
	if opts.SizeOnly {
		return true, nil
	}
	diff := sf.ModTimeNS - remote.ModTimeNS
	if diff < 0 {
		diff = -diff
	}
	return diff <= opts.MtimeTolerance.Nanoseconds(), nil
}

// shouldSkipPull checks whether an existing local file matches the remote entry.
func shouldSkipPull(localPath string, remote manifest.FileEntry, hashKey [32]byte, opts PullOptions) (bool, error) {
	info, err := os.Lstat(localPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	if opts.ChecksumVerify {
		h, _, err := hashLocalFile(localPath, hashKey)
		if err != nil {
			return false, err
		}
		return h == remote.ContentHash && info.Size() == remote.Size, nil
	}
	if info.Size() != remote.Size {
		return false, nil
	}
	if !opts.overwrite() {
		return true, nil
	}
	if opts.SizeOnly {
		return true, nil
	}
	diff := info.ModTime().UnixNano() - remote.ModTimeNS
	if diff < 0 {
		diff = -diff
	}
	return diff <= opts.MtimeTolerance.Nanoseconds(), nil
}

// hashLocalFile streams a local file and computes its keyed BLAKE3-256 digest,
// verifying the open FD did not mutate mid-read.
func hashLocalFile(localPath string, hashKey [32]byte) ([32]byte, os.FileInfo, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return [32]byte{}, nil, err
	}
	defer f.Close()

	before, err := f.Stat()
	if err != nil {
		return [32]byte{}, nil, err
	}
	h, err := blake3.NewKeyed(hashKey[:])
	if err != nil {
		return [32]byte{}, nil, err
	}
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return [32]byte{}, nil, err
	}
	if fileMutated(before, after) {
		return [32]byte{}, nil, fmt.Errorf("%w: %s", ErrSourceMutated, localPath)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out, after, nil
}

func fileMutated(before, after os.FileInfo) bool {
	if before.Size() != after.Size() {
		return true
	}
	if !before.ModTime().Equal(after.ModTime()) {
		return true
	}
	if !os.SameFile(before, after) {
		return true
	}
	return false
}

// mtimeTruncated checks whether SetChtimes lost precision (e.g. FAT32/sdcardfs).
func mtimeTruncated(wantNS int64, got time.Time) bool {
	diff := wantNS - got.UnixNano()
	if diff < 0 {
		diff = -diff
	}
	return diff > int64(time.Millisecond)
}
