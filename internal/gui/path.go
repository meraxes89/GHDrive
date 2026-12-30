package gui

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// VirtualRemoteName is the single virtual rclone remote exposed for the GHDrive vault.
const VirtualRemoteName = "ghdrive"

var (
	// ErrInvalidPath indicates a malformed or traversal path.
	ErrInvalidPath = errors.New("gui: invalid path")
	// ErrLocalDisabled indicates local filesystem access is disabled by default.
	ErrLocalDisabled = errors.New("gui: local filesystem access is disabled")
	// ErrLocalDenied indicates a path escaped the local jail or hit a protected config/state/cache dir.
	ErrLocalDenied = errors.New("gui: local path denied")
)

// Target represents a canonicalized RC path target.
type Target struct {
	IsVault bool
	Path    string // Clean slash-separated logical path ("" for vault root) or relative path under AllowLocalRoot
}

// ParseRCPath canonicalizes rclone's inconsistent (fs, remote) parameter pairs.
// Examples:
//   - ("ghdrive:", "photos/a.jpg") -> IsVault: true, Path: "photos/a.jpg"
//   - ("ghdrive:photos", "a.jpg")  -> IsVault: true, Path: "photos/a.jpg"
//   - ("ghdrive:/", "")            -> IsVault: true, Path: ""
//   - ("/tmp/foo", "bar.txt")      -> IsVault: false, Path: "/tmp/foo/bar.txt" (raw, checked by ResolveLocal)
func ParseRCPath(fsParam, remoteParam string) (Target, error) {
	fsParam = strings.TrimSpace(fsParam)
	remoteParam = strings.TrimSpace(remoteParam)

	if strings.ContainsRune(fsParam, '\x00') || strings.ContainsRune(remoteParam, '\x00') {
		return Target{}, ErrInvalidPath
	}

	prefix := VirtualRemoteName + ":"
	if fsParam == VirtualRemoteName || strings.HasPrefix(fsParam, prefix) {
		base := ""
		if strings.HasPrefix(fsParam, prefix) {
			base = strings.TrimPrefix(fsParam, prefix)
		}
		joined, err := cleanLogical(base, remoteParam)
		if err != nil {
			return Target{}, err
		}
		return Target{IsVault: true, Path: joined}, nil
	}

	// Empty fs defaults to the virtual vault remote for safety.
	if fsParam == "" {
		joined, err := cleanLogical("", remoteParam)
		if err != nil {
			return Target{}, err
		}
		return Target{IsVault: true, Path: joined}, nil
	}

	// Anything else is treated as a local OS filesystem path (must pass LocalJail).
	raw := fsParam
	if remoteParam != "" {
		raw = filepath.Join(fsParam, filepath.FromSlash(remoteParam))
	}
	return Target{IsVault: false, Path: raw}, nil
}

func cleanLogical(base, rel string) (string, error) {
	if strings.Contains(base, "\\") || strings.Contains(rel, "\\") {
		return "", ErrInvalidPath
	}
	base = strings.Trim(base, "/")
	rel = strings.Trim(rel, "/")
	var combined string
	switch {
	case base == "" && rel == "":
		return "", nil
	case base == "":
		combined = rel
	case rel == "":
		combined = base
	default:
		combined = base + "/" + rel
	}
	// Reject explicit traversal segments before path.Clean collapses them.
	for _, seg := range strings.Split(combined, "/") {
		if seg == ".." {
			return "", ErrInvalidPath
		}
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+combined), "/")
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", ErrInvalidPath
	}
	return cleaned, nil
}

// LocalJail restricts optional local filesystem browsing strictly to one root
// directory while denying sensitive GHDrive Config/State/Cache directories.
type LocalJail struct {
	root string
	deny []string
}

// NewLocalJail constructs a LocalJail. An empty root disables local access.
func NewLocalJail(root string, denyDirs []string) (*LocalJail, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return &LocalJail{}, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if eval, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = eval
	}
	var cleanDeny []string
	for _, d := range denyDirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		ad, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		if eval, err := filepath.EvalSymlinks(ad); err == nil {
			ad = eval
		}
		cleanDeny = append(cleanDeny, ad)
	}
	return &LocalJail{root: absRoot, deny: cleanDeny}, nil
}

// Enabled reports whether opt-in local filesystem access is configured.
func (j *LocalJail) Enabled() bool {
	return j != nil && j.root != ""
}

// Root returns the canonical absolute root path (empty when disabled).
func (j *LocalJail) Root() string {
	if j == nil {
		return ""
	}
	return j.root
}

// Resolve validates that rawPath lies inside the jail root, does not escape via
// symlinks, and does not enter any denied directory.
func (j *LocalJail) Resolve(rawPath string) (string, error) {
	if !j.Enabled() {
		return "", ErrLocalDisabled
	}
	if strings.ContainsRune(rawPath, '\x00') {
		return "", ErrInvalidPath
	}
	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(j.root, candidate)
	}
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return "", ErrLocalDenied
	}
	if !isWithin(absCand, j.root) {
		return "", ErrLocalDenied
	}
	// Resolve existing symlinks to defeat escapes.
	if info, err := os.Lstat(absCand); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", ErrLocalDenied
		}
		if eval, err := filepath.EvalSymlinks(absCand); err == nil {
			absCand = eval
			if !isWithin(absCand, j.root) {
				return "", ErrLocalDenied
			}
		}
	}
	for _, d := range j.deny {
		if isWithin(absCand, d) {
			return "", ErrLocalDenied
		}
	}
	return absCand, nil
}

func isWithin(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
