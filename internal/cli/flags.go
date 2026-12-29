package cli

import (
	"fmt"
	"strings"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/engine"
)

// orderedFilterValue is a pflag.Value that preserves exact interleaved order of
// --include, --exclude, and --filter flags without splitting on commas.
type orderedFilterValue struct {
	rules   *[]engine.FilterRule
	mode    string // "include" | "exclude" | "filter"
	display string
}

func (v *orderedFilterValue) String() string { return v.display }
func (v *orderedFilterValue) Type() string   { return "glob" }

func (v *orderedFilterValue) Set(val string) error {
	switch v.mode {
	case "include":
		*v.rules = append(*v.rules, engine.FilterRule{Include: true, Pattern: val})
	case "exclude":
		*v.rules = append(*v.rules, engine.FilterRule{Include: false, Pattern: val})
	case "filter":
		if strings.HasPrefix(val, "+ ") {
			*v.rules = append(*v.rules, engine.FilterRule{Include: true, Pattern: strings.TrimPrefix(val, "+ ")})
		} else if strings.HasPrefix(val, "- ") {
			*v.rules = append(*v.rules, engine.FilterRule{Include: false, Pattern: strings.TrimPrefix(val, "- ")})
		} else {
			return fmt.Errorf("invalid --filter %q: expected \"+ <pattern>\" or \"- <pattern>\"", val)
		}
	}
	v.display = val
	return nil
}

// byteSizeValue adapts S1's config.ParseSize to pflag.Value.
type byteSizeValue struct {
	target *int64
	raw    string
}

func (v *byteSizeValue) String() string {
	if v.raw != "" {
		return v.raw
	}
	return "0"
}
func (v *byteSizeValue) Type() string { return "size" }
func (v *byteSizeValue) Set(val string) error {
	n, err := config.ParseSize(val)
	if err != nil {
		return err
	}
	*v.target = n
	v.raw = val
	return nil
}
