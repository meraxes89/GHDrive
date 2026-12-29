package integration

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIBinary_EndToEnd(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "ghdrive")
	mod := "github.com/meraxes89/GHDrive"
	ldflags := "-X " + mod + "/internal/cli.buildVersion=v9.9.9-test " +
		"-X " + mod + "/internal/cli.buildCommit=abc123def456 " +
		"-X " + mod + "/internal/cli.buildDate=2026-12-29T00:00:00Z"

	build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", ldflags, "-o", bin, "./cmd/ghdrive")
	build.Dir = repoRoot(t)
	build.Env = append(build.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build ghdrive failed: %v\n%s", err, out)
	}

	run := func(env []string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), env...)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec failed: %v", err)
			}
		}
		return out.String(), errBuf.String(), code
	}

	// 1. Exact -ldflags version oracle.
	out, errOut, code := run(nil, "version", "--json")
	if code != 0 {
		t.Fatalf("version failed code=%d stderr=%s", code, errOut)
	}
	var vi struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
		Date    string `json:"date"`
	}
	if err := json.Unmarshal([]byte(out), &vi); err != nil {
		t.Fatalf("invalid version json: %v (%q)", err, out)
	}
	if vi.Version != "v9.9.9-test" || vi.Commit != "abc123def456" || vi.Date != "2026-12-29T00:00:00Z" {
		t.Fatalf("ldflags mismatch: %+v", vi)
	}

	// 2. Full local-store lifecycle via compiled binary.
	storeDir := filepath.Join(root, "remote")
	stateDir := filepath.Join(root, "state")
	cacheDir := filepath.Join(root, "cache")
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	payload := []byte("real binary smoke test payload\n")
	_ = os.WriteFile(filepath.Join(srcDir, "hello.txt"), payload, 0o644)

	common := []string{"--local-store", storeDir, "--state-dir", stateDir, "--cache-dir", cacheDir}
	keyEnv := []string{"GHDRIVE_KEY=binary-test-passphrase"}

	if _, e, c := run(keyEnv, append([]string{"init"}, common...)...); c != 0 {
		t.Fatalf("init code=%d stderr=%s", c, e)
	}
	if _, e, c := run(keyEnv, append([]string{"push", srcDir}, common...)...); c != 0 {
		t.Fatalf("push code=%d stderr=%s", c, e)
	}
	if out, e, c := run(keyEnv, append([]string{"cat", "hello.txt"}, common...)...); c != 0 || out != string(payload) {
		t.Fatalf("cat code=%d out=%q stderr=%s", c, out, e)
	}
	if _, e, c := run(keyEnv, append([]string{"pull", "", dstDir}, common...)...); c != 0 {
		t.Fatalf("pull code=%d stderr=%s", c, e)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "hello.txt"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("pulled mismatch: %q err=%v", got, err)
	}
	if _, _, c := run(nil, append([]string{"cat", "--json", "hello.txt"}, common...)...); c != 2 {
		t.Fatalf("cat --json expected exit 2, got %d", c)
	}
	if out, e, c := run(nil, append([]string{"ls"}, common...)...); c != 0 || !strings.Contains(out, "hello.txt") {
		t.Fatalf("offline ls code=%d out=%q stderr=%s", c, out, e)
	}
	if _, e, c := run(nil, append([]string{"fsck", "--local-only"}, common...)...); c != 0 {
		t.Fatalf("offline fsck code=%d stderr=%s", c, e)
	}
	if _, e, c := run(keyEnv, append([]string{"gc", "--yes"}, common...)...); c != 0 {
		t.Fatalf("gc dry-run code=%d stderr=%s", c, e)
	}
}
