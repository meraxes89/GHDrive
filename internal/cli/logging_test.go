package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCLI_LoggingFlagConflicts(t *testing.T) {
	cases := [][]string{
		{"-q", "-v", "version"},
		{"--log-level", "debug", "-q", "version"},
		{"--log-level", "info", "-v", "version"},
		{"--log-level", "nope", "version"},
		{"--log-format", "date,nope", "version"},
	}
	for _, args := range cases {
		var out, errBuf bytes.Buffer
		code := Execute(args, IOStreams{In: strings.NewReader(""), Out: &out, Err: &errBuf})
		if code != ExitUsageConfigAuth {
			t.Fatalf("Execute(%v) = %d, want %d (stderr=%q)", args, code, ExitUsageConfigAuth, errBuf.String())
		}
	}
}

func TestCLI_JSONStderrPurity(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := Execute([]string{"--json", "--log-level", "bogus", "version"}, IOStreams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errBuf,
	})
	if code != ExitUsageConfigAuth {
		t.Fatalf("expected ExitUsageConfigAuth, got %d", code)
	}
	var payload map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(errBuf.Bytes()), &payload); err != nil {
		t.Fatalf("stderr under --json must be pure JSON object, got %q: %v", errBuf.String(), err)
	}
	if payload["code"] != float64(ExitUsageConfigAuth) {
		t.Fatalf("unexpected error JSON: %+v", payload)
	}
}

func TestCLI_LogFilePermissionsAndJSONFormat(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "ghdrive.log")
	var out, errBuf bytes.Buffer
	code := Execute([]string{
		"--log-file", logPath,
		"--log-file-format", "json",
		"version",
	}, IOStreams{In: strings.NewReader(""), Out: &out, Err: &errBuf})
	if code != ExitOK {
		t.Fatalf("Execute version failed: code=%d stderr=%q", code, errBuf.String())
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("expected log file created: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0600 perms on log file, got %o", info.Mode().Perm())
	}
}
