package bwlimit

import (
	"fmt"
	"strings"
)

// ParseSpec parses "<rate>" or "<up>:<down>" accepting optional "/s" suffix and
// "0"/"off" per direction. Uses parseSize (e.g. config.ParseSize) for byte units.
func ParseSpec(spec string, parseSize func(string) (int64, error)) (upBPS, downBPS int64, err error) {
	s := strings.TrimSpace(spec)
	if s == "" || strings.EqualFold(s, "off") || s == "0" {
		return 0, 0, nil
	}
	parts := strings.Split(s, ":")
	if len(parts) > 2 {
		return 0, 0, fmt.Errorf("%w: %q (expected <rate> or <up>:<down>)", ErrInvalidRate, spec)
	}
	up, err := parseOneRate(parts[0], parseSize)
	if err != nil {
		return 0, 0, err
	}
	if len(parts) == 1 {
		return up, up, nil
	}
	down, err := parseOneRate(parts[1], parseSize)
	if err != nil {
		return 0, 0, err
	}
	return up, down, nil
}

func parseOneRate(raw string, parseSize func(string) (int64, error)) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "off") || s == "0" {
		return 0, nil
	}
	s = strings.TrimSuffix(s, "/s")
	s = strings.TrimSuffix(s, "/S")
	n, err := parseSize(s)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidRate, err)
	}
	if n < 0 || (n > 0 && n < MinRateBPS) {
		return 0, fmt.Errorf("%w: %d B/s (must be 0 or >= %d)", ErrInvalidRate, n, MinRateBPS)
	}
	return n, nil
}
