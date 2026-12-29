package logx

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"
)

const (
	LevelDebug  = slog.LevelDebug // -4
	LevelInfo   = slog.LevelInfo  //  0
	LevelNotice = slog.Level(2)   //  2 (default user-facing milestone level)
	LevelWarn   = slog.LevelWarn  //  4
	LevelError  = slog.LevelError //  8
	LevelOff    = slog.Level(12)  // 12 (suppresses all records on a sink)
)

// ParseLevel accepts case-insensitive: debug, info, notice, warn, warning, error, off.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug, nil
	case "info":
		return LevelInfo, nil
	case "notice":
		return LevelNotice, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	case "off":
		return LevelOff, nil
	default:
		return 0, fmt.Errorf("invalid log level %q (expected debug, info, notice, warn, error, or off)", s)
	}
}

// LevelString returns the canonical display label for a slog.Level.
func LevelString(l slog.Level) string {
	switch {
	case l >= LevelOff:
		return "OFF"
	case l >= LevelError:
		return "ERROR"
	case l >= LevelWarn:
		return "WARN"
	case l >= LevelNotice:
		return "NOTICE"
	case l >= LevelInfo:
		return "INFO"
	default:
		return "DEBUG"
	}
}

// Notice logs at LevelNotice while preserving accurate caller PC for shortfile/longfile.
func Notice(ctx context.Context, l *slog.Logger, msg string, args ...any) {
	if l == nil || !l.Enabled(ctx, LevelNotice) {
		return
	}
	var pcs [1]uintptr
	runtime.Callers(2, pcs[:])
	r := slog.NewRecord(time.Now(), LevelNotice, msg, pcs[0])
	r.Add(args...)
	_ = l.Handler().Handle(ctx, r)
}

// Object returns the canonical attribute rendered as "<object>: <msg>" in text mode.
func Object(path string) slog.Attr { return slog.String("object", path) }
