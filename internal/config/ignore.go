package config

import (
	"bufio"
	"fmt"
	"os"
	"path"
	"strings"
)

// IgnoreMatcher evaluates relative POSIX paths against .gitignore-style rules
// loaded from a .ghdriveignore file or CLI --exclude flags.
//
// Supported syntax:
//   - Blank lines and unescaped '#' comments
//   - Escaped '\#' and '\ ' literals
//   - '!' negation rules (last matching rule wins)
//   - Trailing '/' for directory-only rules (also ignores descendants)
//   - Leading '/' to anchor a pattern to the sync root
//   - '**' globstar matching zero or more path segments
//   - Standard path.Match globs (*, ?, [...])
type IgnoreMatcher struct {
	rules []ignoreRule
}

type ignoreRule struct {
	negate   bool
	dirOnly  bool
	anchored bool
	segments []string // split pattern segments (may include "**")
}

// NewIgnoreMatcher compiles raw pattern lines into an IgnoreMatcher.
// Malformed glob syntax returns ErrInvalidIgnorePattern with line context.
func NewIgnoreMatcher(patterns []string) (*IgnoreMatcher, error) {
	m := &IgnoreMatcher{}
	for idx, raw := range patterns {
		lineNo := idx + 1
		line := strings.TrimRight(raw, "\r")
		line = trimUnescapedTrailingSpaces(line)
		if line == "" {
			continue
		}
		// Full-line unescaped comment.
		if strings.HasPrefix(line, "#") {
			continue
		}
		// Strip leading escape for literal '#' or '!'.
		escapedBang := strings.HasPrefix(line, `\!`)
		if strings.HasPrefix(line, `\#`) || escapedBang {
			line = line[1:]
		}
		line = unescapeSpaces(line)

		negate := false
		if !escapedBang && strings.HasPrefix(line, "!") {
			negate = true
			line = line[1:]
			if line == "" {
				continue
			}
		}

		// Normalize separators and leading "./".
		line = strings.ReplaceAll(line, "\\", "/")
		line = strings.TrimPrefix(line, "./")

		dirOnly := strings.HasSuffix(line, "/")
		line = strings.TrimSuffix(line, "/")
		if line == "" {
			continue
		}

		anchored := strings.HasPrefix(line, "/")
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		if strings.Contains(line, "/") {
			anchored = true
		}

		segs := strings.Split(line, "/")
		for _, seg := range segs {
			if seg == "**" {
				continue
			}
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("%w: line %d pattern %q: %v", ErrInvalidIgnorePattern, lineNo, raw, err)
			}
		}

		m.rules = append(m.rules, ignoreRule{
			negate:   negate,
			dirOnly:  dirOnly,
			anchored: anchored,
			segments: segs,
		})
	}
	return m, nil
}

// LoadIgnoreFile parses a .ghdriveignore file.
// Returns an empty matcher (and nil error) if the file does not exist.
func LoadIgnoreFile(filePath string) (*IgnoreMatcher, error) {
	f, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return &IgnoreMatcher{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	m, err := NewIgnoreMatcher(lines)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filePath, err)
	}
	return m, nil
}

// Match reports whether relPath (slash-separated, relative to sync root) is ignored.
// Rules are evaluated in order; the last matching rule wins.
func (m *IgnoreMatcher) Match(relPath string, isDir bool) bool {
	if m == nil || len(m.rules) == 0 {
		return false
	}
	clean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "/")
	if clean == "" || clean == "." {
		return false
	}
	pathSegs := strings.Split(clean, "/")

	ignored := false
	for _, r := range m.rules {
		if r.matches(pathSegs, isDir) {
			ignored = !r.negate
		}
	}
	return ignored
}

func (r ignoreRule) matches(pathSegs []string, isDir bool) bool {
	if !r.anchored {
		// Unanchored single-segment pattern (e.g. "*.log", "node_modules/").
		pat := r.segments[0]
		for i, seg := range pathSegs {
			segIsDir := isDir || i < len(pathSegs)-1
			if r.dirOnly && !segIsDir {
				continue
			}
			if matched, _ := path.Match(pat, seg); matched {
				return true
			}
		}
		return false
	}

	// Anchored pattern: match the full path, or any parent directory prefix
	// (so ignoring "build/" or "a/b" also ignores descendants like "build/out.o").
	if matchSegments(r.segments, pathSegs) {
		if !r.dirOnly || isDir {
			return true
		}
	}
	for prefixLen := 1; prefixLen < len(pathSegs); prefixLen++ {
		if matchSegments(r.segments, pathSegs[:prefixLen]) {
			return true
		}
	}
	return false
}

// matchSegments matches pattern segments (supporting "**" for zero or more
// segments) against path segments.
func matchSegments(pat, name []string) bool {
	// Iterative/memoized DP avoids exponential blowup on multiple "**".
	memo := make([][]int8, len(pat)+1)
	for i := range memo {
		memo[i] = make([]int8, len(name)+1)
	}
	var dp func(pi, ni int) bool
	dp = func(pi, ni int) bool {
		if memo[pi][ni] != 0 {
			return memo[pi][ni] == 1
		}
		var ok bool
		switch {
		case pi == len(pat) && ni == len(name):
			ok = true
		case pi == len(pat):
			ok = false
		case pat[pi] == "**":
			// Match zero segments or consume one segment.
			ok = dp(pi+1, ni) || (ni < len(name) && dp(pi, ni+1))
		case ni == len(name):
			ok = false
		default:
			matched, _ := path.Match(pat[pi], name[ni])
			ok = matched && dp(pi+1, ni+1)
		}
		if ok {
			memo[pi][ni] = 1
		} else {
			memo[pi][ni] = -1
		}
		return ok
	}
	return dp(0, 0)
}

func trimUnescapedTrailingSpaces(s string) string {
	for len(s) > 0 && s[len(s)-1] == ' ' {
		if len(s) >= 2 && s[len(s)-2] == '\\' {
			break
		}
		s = s[:len(s)-1]
	}
	return strings.TrimLeft(s, " \t")
}

func unescapeSpaces(s string) string {
	return strings.ReplaceAll(s, `\ `, " ")
}
