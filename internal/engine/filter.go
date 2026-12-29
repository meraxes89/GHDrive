package engine

import (
	"path"
	"strings"
)

// Filter evaluates ordered rclone-style include/exclude rules on POSIX paths.
// First matching rule wins. If rules are empty, all paths match.
// If the list has only include rules and none match, the path is excluded.
type Filter struct {
	rules       []FilterRule
	hasIncludes bool
	hasExcludes bool
}

// NewFilter compiles an ordered list of FilterRules.
func NewFilter(rules []FilterRule) *Filter {
	f := &Filter{rules: rules}
	for _, r := range rules {
		if r.Include {
			f.hasIncludes = true
		} else {
			f.hasExcludes = true
		}
	}
	return f
}

// Match reports whether logicalPath (POSIX relative, no leading slash) is allowed.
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
