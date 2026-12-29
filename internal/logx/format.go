package logx

import (
	"fmt"
	"strings"
)

// Format is a bitmask controlling text vs JSON log record formatting.
type Format uint32

const (
	FormatDate         Format = 1 << iota // 2006/01/02
	FormatTime                            // 15:04:05
	FormatMicroseconds                    // 15:04:05.000000 (implies FormatTime)
	FormatUTC                             // Format timestamps in UTC
	FormatShortFile                       // pkg/file.go:line (-trimpath safe)
	FormatLongFile                        // full/path/file.go:line
	FormatPID                             // [pid]
	FormatNoLevel                         // Omit level column in text mode
	FormatJSON                            // Emit structured JSON line
)

// DefaultFormat matches rclone's readable date+time header.
const DefaultFormat = FormatDate | FormatTime

// ParseFormat parses comma-separated format flags (case-insensitive) and rejects unknown tokens.
func ParseFormat(csv string) (Format, error) {
	trimmed := strings.TrimSpace(csv)
	if trimmed == "" {
		return DefaultFormat, nil
	}
	var f Format
	for _, part := range strings.Split(trimmed, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if tok == "" {
			continue
		}
		switch tok {
		case "date":
			f |= FormatDate
		case "time":
			f |= FormatTime
		case "microseconds":
			f |= FormatMicroseconds
		case "utc":
			f |= FormatUTC
		case "shortfile":
			f |= FormatShortFile
		case "longfile":
			f |= FormatLongFile
		case "pid":
			f |= FormatPID
		case "nolevel":
			f |= FormatNoLevel
		case "json":
			f |= FormatJSON
		default:
			return 0, fmt.Errorf("invalid log format flag %q (expected date, time, microseconds, UTC, shortfile, longfile, pid, nolevel, json)", part)
		}
	}
	return f, nil
}
