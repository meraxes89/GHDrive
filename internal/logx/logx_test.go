package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDerivedHandler_HookPropagationAndIdempotentRestore(t *testing.T) {
	var primaryBuf, hookBuf, fileBuf bytes.Buffer
	core := NewCore(
		SinkConfig{Writer: &primaryBuf, Level: LevelNotice, Format: DefaultFormat, Color: true},
		SinkConfig{Writer: &fileBuf, Level: LevelDebug, Format: FormatJSON, Color: false},
	)
	child := core.Logger().With("component", "engine")

	restore := core.PushPrimaryWriter(&hookBuf)
	child.Info("should go only to file")
	Notice(context.Background(), child.WithGroup("op"), "milestone reached", Object("docs/a.pdf"), "bytes", 42)
	// Double restore must be idempotent and never panic or corrupt stack.
	restore()
	restore()
	Notice(context.Background(), child, "back on primary")

	if strings.Contains(primaryBuf.String(), "milestone reached") {
		t.Fatalf("expected hooked log NOT on primary, got %q", primaryBuf.String())
	}
	if !strings.Contains(hookBuf.String(), "milestone reached") || !strings.Contains(hookBuf.String(), "op.object=docs/a.pdf") {
		t.Fatalf("expected hooked log on hookBuf, got %q", hookBuf.String())
	}
	if !strings.Contains(primaryBuf.String(), "back on primary") {
		t.Fatalf("expected restored log on primary, got %q", primaryBuf.String())
	}
	// File sink must receive DEBUG/INFO/NOTICE as raw uncolorized JSON.
	if strings.Contains(fileBuf.String(), "\x1b[") {
		t.Fatalf("ANSI escape leaked into file sink: %q", fileBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(fileBuf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON lines in file sink, got %d: %q", len(lines), fileBuf.String())
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatalf("invalid JSON line: %v (%s)", err, lines[1])
	}
	if rec["level"] != "NOTICE" || rec["component"] != "engine" || rec["op.object"] != "docs/a.pdf" || rec["op.bytes"] != float64(42) {
		t.Fatalf("unexpected JSON record: %+v", rec)
	}
}

type cyclicValuer struct {
	core *Core
	hit  bool
}

func (v *cyclicValuer) LogValue() slog.Value {
	if !v.hit {
		v.hit = true
		// Re-entrant logging inside LogValuer must NOT deadlock.
		v.core.Logger().Info("nested inside LogValuer")
	}
	return slog.AnyValue(v)
}

func TestLogValuer_NoDeadlockAndDepthCap(t *testing.T) {
	var buf bytes.Buffer
	core := NewCore(SinkConfig{Writer: &buf, Level: LevelDebug, Format: FormatDate | FormatTime})
	l := core.Logger()
	l.Info("outer", "cyc", &cyclicValuer{core: core})
	out := buf.String()
	if !strings.Contains(out, "nested inside LogValuer") {
		t.Fatalf("expected nested log line, got %q", out)
	}
	if !strings.Contains(out, "[MAX_DEPTH]") && !strings.Contains(out, "LogValue called too many times") {
		t.Fatalf("expected recursion cap for cyclic LogValuer, got %q", out)
	}
}

func TestScrubber_PreEncodeJSONAndCloseWipe(t *testing.T) {
	var buf bytes.Buffer
	core := NewCore(SinkConfig{Writer: &buf, Level: LevelDebug, Format: FormatJSON})
	// Escapable secret containing quotes and backslash (must still produce valid JSON).
	secret := []byte(`abc"def\ghi+jkl`)
	short := []byte("1234567") // len < 8 must NOT be registered/scrubbed
	core.RegisterSecret(secret)
	core.RegisterSecret(short)

	l := core.Logger()
	l.Info("upload",
		"raw", string(secret),
		"url", "https://cdn.example.com/blob?sig=topsecret999&token=tok123&X-Amz-Signature=deadbeef&ok=1",
		"auth", "Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
		"short", string(short),
		"err", errors.New("failed with "+string(secret)),
	)

	line := strings.TrimSpace(buf.String())
	var rec map[string]any
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("scrubbing broke JSON: %v\nline=%s", err, line)
	}
	if strings.Contains(line, `abc\"def`) || strings.Contains(line, "topsecret999") || strings.Contains(line, "tok123") || strings.Contains(line, "deadbeef") || strings.Contains(line, "eyJhbGciOi") {
		t.Fatalf("secret leaked in JSON log: %s", line)
	}
	if rec["short"] != "1234567" {
		t.Fatalf("short string (<8) should not be scrubbed, got %v", rec["short"])
	}
	if !strings.Contains(rec["url"].(string), "ok=1") {
		t.Fatalf("non-sensitive query param should be preserved, got %v", rec["url"])
	}

	// Verify Close() zeroes all stored secret byte buffers.
	core.scrubber.mu.RLock()
	held := core.scrubber.secrets
	core.scrubber.mu.RUnlock()
	if len(held) == 0 {
		t.Fatalf("expected stored secret buffers before Close")
	}
	_ = core.Close()
	for i, s := range held {
		for j, b := range s {
			if b != 0 {
				t.Fatalf("secret buffer[%d][%d] not zeroed after Close: %d", i, j, b)
			}
		}
	}
}

func TestSanitizeDisplay_ControlsAndBidi(t *testing.T) {
	in := "evil\x1b[31m\x7f\u0085\u202eexe.txt\u2066"
	out := SanitizeDisplay(in)
	if strings.ContainsAny(out, "\x1b\x7f\u0085\u202e\u2066") {
		t.Fatalf("unsanitized control/bidi rune remained: %q", out)
	}
	if !strings.Contains(out, `\x1b`) || !strings.Contains(out, `\u202e`) {
		t.Fatalf("expected escaped sequences, got %q", out)
	}
}

func TestRotatingFile_SizeAndBackupsAndDirReject(t *testing.T) {
	dir := t.TempDir()
	// Directory path must fail fast.
	if _, err := OpenRotatingFile(FileOptions{Path: dir}); err == nil {
		t.Fatalf("expected error opening directory as log file")
	}

	path := filepath.Join(dir, "ghdrive.log")
	rf, err := OpenRotatingFile(FileOptions{Path: path, MaxSize: 512, MaxBackups: 2})
	if err != nil {
		t.Fatalf("OpenRotatingFile: %v", err)
	}
	line := strings.Repeat("a", 120) + "\n"
	for i := 0; i < 20; i++ {
		if _, err := rf.Write([]byte(line)); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	if err := rf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, p := range []string{path, path + ".1", path + ".2"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected rotated file %s to exist: %v", p, err)
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("expected backup .3 to not exist with MaxBackups=2")
	}
}

func TestConcurrentLineIntegrity(t *testing.T) {
	var buf bytes.Buffer
	core := NewCore(SinkConfig{Writer: &buf, Level: LevelInfo, Format: FormatDate | FormatTime | FormatJSON})
	l := core.Logger()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cl := l.With("worker", id)
			for i := 0; i < 50; i++ {
				cl.Info(fmt.Sprintf("msg-%d-%d", id, i), "seq", i)
			}
		}(g)
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 400 {
		t.Fatalf("expected 400 lines, got %d", len(lines))
	}
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("corrupt JSON at line %d: %v (%q)", i, err, line)
		}
	}
}

func TestParseLevelAndFormat(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want slog.Level
	}{
		{"debug", LevelDebug},
		{"INFO", LevelInfo},
		{"notice", LevelNotice},
		{"warn", LevelWarn},
		{"warning", LevelWarn},
		{"error", LevelError},
		{"off", LevelOff},
	} {
		got, err := ParseLevel(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseLevel(%q) = (%v, %v), want %v", tc.in, got, err, tc.want)
		}
	}
	if _, err := ParseLevel("bogus"); err == nil {
		t.Fatalf("expected error for invalid level")
	}
	f, err := ParseFormat("date,time,shortfile,pid,json")
	if err != nil {
		t.Fatalf("ParseFormat: %v", err)
	}
	if f&(FormatDate|FormatTime|FormatShortFile|FormatPID|FormatJSON) == 0 {
		t.Fatalf("missing expected format bits: %b", f)
	}
	if _, err := ParseFormat("date,nope"); err == nil {
		t.Fatalf("expected error for unknown format flag")
	}
}
