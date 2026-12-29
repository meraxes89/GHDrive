package engine

import (
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
)

// FilterConfig defines extended rclone-style filter rules, size/age bounds,
// and directory exclusion markers evaluated against a frozen timestamp.
type FilterConfig struct {
	Rules            []FilterRule  // Ordered globs (after .ghdriveignore)
	MinSize          int64         // -1 = unset (>= 0 includes size == MinSize)
	MaxSize          int64         // -1 = unset (0 matches empty files only)
	MinAge           time.Duration // -1 = unset (keep if frozenNow.Sub(mtime) >= MinAge)
	MaxAge           time.Duration // -1 = unset (keep if frozenNow.Sub(mtime) <= MaxAge)
	ExcludeIfPresent []string      // Validated bare filenames (no '/', '\', '..')
	Now              time.Time     // Frozen once at transfer start
}

// DefaultFilterConfig returns a FilterConfig with all size/age bounds unset (-1).
func DefaultFilterConfig() FilterConfig {
	return FilterConfig{
		MinSize: -1,
		MaxSize: -1,
		MinAge:  -1,
		MaxAge:  -1,
	}
}

// ValidateExcludeIfPresent rejects marker names containing path separators,
// traversal segments, NUL, or empty strings.
func ValidateExcludeIfPresent(markers []string) error {
	for _, m := range markers {
		if m == "" || m == "." || m == ".." {
			return fmt.Errorf("%w: invalid --exclude-if-present marker %q", ErrInvalidConfig, m)
		}
		if strings.ContainsAny(m, "/\\\x00") {
			return fmt.Errorf("%w: --exclude-if-present marker %q must be a bare filename", ErrInvalidConfig, m)
		}
	}
	return nil
}

// ParseAge parses a case-sensitive duration ("30s","15m","24h","7d","2w","3M","1y","500ms")
// OR an absolute timestamp (RFC3339 / "2006-01-02" UTC, converted relative to now).
// Case-sensitive: 'M' = 30 days (month), 'm' = 1 minute. Rejects negative values.
func ParseAge(s string, now time.Time) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("%w: empty age specification", ErrInvalidConfig)
	}
	// Absolute RFC3339 timestamp.
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		d := now.Sub(t)
		if d < 0 {
			return 0, fmt.Errorf("%w: timestamp %q is in the future", ErrInvalidConfig, s)
		}
		return d, nil
	}
	// Absolute YYYY-MM-DD (UTC midnight).
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			d := now.Sub(t)
			if d < 0 {
				return 0, fmt.Errorf("%w: date %q is in the future", ErrInvalidConfig, s)
			}
			return d, nil
		}
	}
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("%w: negative age %q is not allowed", ErrInvalidConfig, s)
	}
	// Parse number + case-sensitive unit suffix.
	var numEnd int
	for numEnd < len(s) && ((s[numEnd] >= '0' && s[numEnd] <= '9') || s[numEnd] == '.') {
		numEnd++
	}
	if numEnd == 0 {
		return 0, fmt.Errorf("%w: invalid age %q", ErrInvalidConfig, s)
	}
	val, err := strconv.ParseFloat(s[:numEnd], 64)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("%w: invalid age %q", ErrInvalidConfig, s)
	}
	unit := s[numEnd:]
	var mult time.Duration
	switch unit {
	case "ms":
		mult = time.Millisecond
	case "s":
		mult = time.Second
	case "m":
		mult = time.Minute
	case "h":
		mult = time.Hour
	case "d":
		mult = 24 * time.Hour
	case "w":
		mult = 7 * 24 * time.Hour
	case "M":
		mult = 30 * 24 * time.Hour
	case "y":
		mult = 365 * 24 * time.Hour
	default:
		return 0, fmt.Errorf("%w: unsupported age unit %q in %q (use ms, s, m, h, d, w, M, y, or RFC3339/YYYY-MM-DD)", ErrInvalidConfig, unit, s)
	}
	return time.Duration(val * float64(mult)), nil
}

// Filter evaluates ordered rclone-style include/exclude rules plus optional
// size, age, and directory-exclusion constraints on POSIX paths.
// First matching glob rule wins. If rules are empty, all paths match.
// If the list has only include rules and none match, the path is excluded.
type Filter struct {
	rules       []FilterRule
	hasIncludes bool
	hasExcludes bool
	minSize     int64
	maxSize     int64
	minAge      time.Duration
	maxAge      time.Duration
	markers     []string
	now         time.Time
}

// NewFilter compiles an ordered list of FilterRules with no size/age limits.
func NewFilter(rules []FilterRule) *Filter {
	f := &Filter{
		rules:   rules,
		minSize: -1,
		maxSize: -1,
		minAge:  -1,
		maxAge:  -1,
	}
	for _, r := range rules {
		if r.Include {
			f.hasIncludes = true
		} else {
			f.hasExcludes = true
		}
	}
	return f
}

// NewFilterFromConfig compiles a FilterConfig with a frozen reference time.
func NewFilterFromConfig(cfg FilterConfig, fallbackNow time.Time) (*Filter, error) {
	if err := ValidateExcludeIfPresent(cfg.ExcludeIfPresent); err != nil {
		return nil, err
	}
	f := NewFilter(cfg.Rules)
	f.minSize = cfg.MinSize
	f.maxSize = cfg.MaxSize
	f.minAge = cfg.MinAge
	f.maxAge = cfg.MaxAge
	// Treat zero-value struct cleanly when caller didn't call DefaultFilterConfig.
	if cfg.MinSize == 0 && cfg.MaxSize == 0 && cfg.MinAge == 0 && cfg.MaxAge == 0 {
		// Caller constructed empty FilterConfig{} — treat as unset.
		f.minSize = -1
		f.maxSize = -1
		f.minAge = -1
		f.maxAge = -1
	}
	f.markers = append([]string(nil), cfg.ExcludeIfPresent...)
	if !cfg.Now.IsZero() {
		f.now = cfg.Now
	} else {
		f.now = fallbackNow
	}
	return f, nil
}

// Markers returns the configured --exclude-if-present bare filenames.
func (f *Filter) Markers() []string {
	if f == nil {
		return nil
	}
	return f.markers
}

// HasMetaFilters reports whether any size or age filter is active.
func (f *Filter) HasMetaFilters() bool {
	if f == nil {
		return false
	}
	return f.minSize >= 0 || f.maxSize >= 0 || f.minAge >= 0 || f.maxAge >= 0
}

// Match reports whether logicalPath (POSIX relative, no leading slash) is allowed
// by glob rules alone.
func (f *Filter) Match(logicalPath string) bool {
	if f == nil || len(f.rules) == 0 {
		return true
	}
	clean := strings.TrimPrefix(path.Clean("/"+logicalPath), "/")
	base := path.Base(clean)

	for _, r := range f.rules {
		pat := strings.TrimPrefix(strings.ReplaceAll(r.Pattern, "\\", "/"), "/")
		if pat == "" {
			continue
		}
		if matchGlob(pat, clean) || (!strings.Contains(pat, "/") && matchGlob(pat, base)) {
			return r.Include
		}
	}

	// If only include rules exist, anything unmatched is excluded.
	if f.hasIncludes && !f.hasExcludes {
		return false
	}
	return true
}

// MatchMeta reports whether logicalPath with the given size and mtimeNS passes
// both ordered glob rules and active size/age constraints.
func (f *Filter) MatchMeta(logicalPath string, size int64, mtimeNS int64) bool {
	if !f.Match(logicalPath) {
		return false
	}
	if f == nil {
		return true
	}
	if f.minSize >= 0 && size < f.minSize {
		return false
	}
	if f.maxSize >= 0 && size > f.maxSize {
		return false
	}
	if f.minAge >= 0 || f.maxAge >= 0 {
		ref := f.now
		if ref.IsZero() {
			ref = time.Now()
		}
		age := ref.Sub(time.Unix(0, mtimeNS))
		if f.minAge >= 0 && age < f.minAge {
			return false
		}
		if f.maxAge >= 0 && age > f.maxAge {
			return false
		}
	}
	return true
}

// IsInExcludedDir reports whether logicalPath equals or is nested inside any dir in excludedDirs.
func IsInExcludedDir(logicalPath string, excludedDirs map[string]struct{}, rootExcluded bool) bool {
	if rootExcluded {
		return true
	}
	if len(excludedDirs) == 0 {
		return false
	}
	for d := range excludedDirs {
		if d == "" {
			return true
		}
		if logicalPath == d || strings.HasPrefix(logicalPath, d+"/") {
			return true
		}
	}
	return false
}

// matchGlob matches pattern against target supporting *, ?, and ** across slashes.
func matchGlob(pattern, target string) bool {
	if !strings.Contains(pattern, "**") {
		ok, err := path.Match(pattern, target)
		return err == nil && ok
	}
	pParts := strings.Split(pattern, "/")
	tParts := strings.Split(target, "/")
	return matchParts(pParts, tParts)
}

func matchParts(p, t []string) bool {
	for len(p) > 0 {
		if p[0] == "**" {
			// Collapse consecutive **.
			for len(p) > 1 && p[1] == "**" {
				p = p[1:]
			}
			if len(p) == 1 {
				return true
			}
			for i := 0; i <= len(t); i++ {
				if matchParts(p[1:], t[i:]) {
					return true
				}
			}
			return false
		}
		if len(t) == 0 {
			return false
		}
		ok, err := path.Match(p[0], t[0])
		if err != nil || !ok {
			return false
		}
		p = p[1:]
		t = t[1:]
	}
	return len(t) == 0
}
