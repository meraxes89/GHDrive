package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meraxes89/GHDrive/internal/engine"
)

func runCLI(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	streams := IOStreams{
		In:       strings.NewReader(stdin),
		Out:      &outBuf,
		Err:      &errBuf,
		IsTTYIn:  false,
		IsTTYOut: false,
		IsTTYErr: false,
		NoColor:  true,
	}
	code = Execute(args, streams)
	return code, outBuf.String(), errBuf.String()
}

func TestCLI_EndToEnd_LocalStore(t *testing.T) {
	root := t.TempDir()
	storeDir := filepath.Join(root, "remote")
	stateDir := filepath.Join(root, "state")
	cacheDir := filepath.Join(root, "cache")
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")

	t.Setenv("GHDRIVE_KEY", "test-passphrase-12345")
	t.Setenv("GHDRIVE_TOKEN", "")

	// 1. version (no config needed)
	code, out, errOut := runCLI(t, "", "version", "--json")
	if code != ExitOK {
		t.Fatalf("version failed code=%d stderr=%s", code, errOut)
	}
	var vInfo VersionInfo
	if err := json.Unmarshal([]byte(out), &vInfo); err != nil {
		t.Fatalf("version invalid JSON: %v (%q)", err, out)
	}

	common := []string{"--local-store", storeDir, "--state-dir", stateDir, "--cache-dir", cacheDir}

	// 2. init
	code, _, errOut = runCLI(t, "", append([]string{"init"}, common...)...)
	if code != ExitOK {
		t.Fatalf("init failed code=%d stderr=%s", code, errOut)
	}

	// Prepare local files.
	_ = os.MkdirAll(filepath.Join(srcDir, "docs"), 0o755)
	wantHello := []byte("hello encrypted ghdrive!\n")
	if err := os.WriteFile(filepath.Join(srcDir, "docs", "hello.txt"), wantHello, 0o644); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "notes.md"), []byte("# Notes"), 0o644); err != nil {
		t.Fatalf("write notes: %v", err)
	}

	// 3. push
	pushArgs := append([]string{"push", srcDir, "--json"}, common...)
	code, out, errOut = runCLI(t, "", pushArgs...)
	if code != ExitOK {
		t.Fatalf("push failed code=%d stderr=%s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var lastEnv map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &lastEnv); err != nil || lastEnv["type"] != "result" {
		t.Fatalf("push --json last line should be result envelope, got %q", lines[len(lines)-1])
	}

	// 4. Offline browse commands (NO GHDRIVE_KEY, NO GHDRIVE_TOKEN!).
	t.Setenv("GHDRIVE_KEY", "")
	code, out, errOut = runCLI(t, "", append([]string{"ls", "-r"}, common...)...)
	if code != ExitOK || !strings.Contains(out, "docs/hello.txt") {
		t.Fatalf("offline ls failed code=%d out=%q err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", append([]string{"tree"}, common...)...)
	if code != ExitOK || !strings.Contains(out, "hello.txt") {
		t.Fatalf("offline tree failed code=%d out=%q err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", append([]string{"find", "HELLO"}, common...)...)
	if code != ExitOK || !strings.Contains(out, "docs/hello.txt") {
		t.Fatalf("offline find failed code=%d out=%q err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", append([]string{"stat", "docs/hello.txt", "--json"}, common...)...)
	if code != ExitOK || !strings.Contains(out, "content_hash") {
		t.Fatalf("offline stat failed code=%d out=%q err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", append([]string{"status", "--json"}, common...)...)
	if code != ExitOK || !strings.Contains(out, `"remote_checked": false`) {
		t.Fatalf("offline status failed code=%d out=%q err=%s", code, out, errOut)
	}
	code, _, errOut = runCLI(t, "", append([]string{"fsck", "--local-only"}, common...)...)
	if code != ExitOK {
		t.Fatalf("offline fsck --local-only failed code=%d err=%s", code, errOut)
	}

	// Restore key for remote ops.
	t.Setenv("GHDRIVE_KEY", "test-passphrase-12345")

	// 5. cat raw byte purity + cat --json rejected (exit 2).
	code, out, errOut = runCLI(t, "", append([]string{"cat", "docs/hello.txt"}, common...)...)
	if code != ExitOK || out != string(wantHello) {
		t.Fatalf("cat mismatch code=%d out=%q want=%q err=%s", code, out, wantHello, errOut)
	}
	code, _, _ = runCLI(t, "", append([]string{"cat", "--json", "docs/hello.txt"}, common...)...)
	if code != ExitUsageConfigAuth {
		t.Fatalf("cat --json expected exit 2, got %d", code)
	}

	// 6. pull requires exact 2 args.
	code, _, _ = runCLI(t, "", append([]string{"pull", dstDir}, common...)...)
	if code == ExitOK {
		t.Fatalf("1-arg pull should fail")
	}
	code, _, errOut = runCLI(t, "", append([]string{"pull", "", dstDir}, common...)...)
	if code != ExitOK {
		t.Fatalf("pull failed code=%d stderr=%s", code, errOut)
	}
	gotPulled, err := os.ReadFile(filepath.Join(dstDir, "docs", "hello.txt"))
	if err != nil || !bytes.Equal(gotPulled, wantHello) {
		t.Fatalf("pulled content mismatch: %q err=%v", gotPulled, err)
	}

	// 7. mv & rm guards.
	code, _, _ = runCLI(t, "", append([]string{"rm", "-r", "--yes", ""}, common...)...)
	if code != ExitUsageConfigAuth {
		t.Fatalf("rm root expected exit 2, got %d", code)
	}
	code, _, _ = runCLI(t, "", append([]string{"rm", "docs"}, common...)...)
	if code != ExitConflictBlocked {
		t.Fatalf("rm non-empty dir without -r expected exit 3, got %d", code)
	}
	code, _, _ = runCLI(t, "", append([]string{"mv", "notes.md", "docs/hello.txt"}, common...)...)
	if code != ExitConflictBlocked {
		t.Fatalf("mv overwrite without --force expected exit 3, got %d", code)
	}
	code, _, errOut = runCLI(t, "", append([]string{"mv", "notes.md", "notes_renamed.md"}, common...)...)
	if code != ExitOK {
		t.Fatalf("mv failed code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLI(t, "", append([]string{"rm", "-r", "--yes", "docs"}, common...)...)
	if code != ExitOK {
		t.Fatalf("rm -r --yes failed code=%d err=%s", code, errOut)
	}

	// 8. compact, fsck, gc dry-run.
	code, _, errOut = runCLI(t, "", append([]string{"compact"}, common...)...)
	if code != ExitOK {
		t.Fatalf("compact failed code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLI(t, "", append([]string{"fsck"}, common...)...)
	if code != ExitOK {
		t.Fatalf("fsck failed code=%d err=%s", code, errOut)
	}
	code, _, errOut = runCLI(t, "", append([]string{"gc", "--yes"}, common...)...)
	if code != ExitOK {
		t.Fatalf("gc dry-run failed code=%d err=%s", code, errOut)
	}
	code, _, _ = runCLI(t, "", append([]string{"gc", "--dry-run", "--execute"}, common...)...)
	if code != ExitUsageConfigAuth {
		t.Fatalf("gc --dry-run --execute expected exit 2, got %d", code)
	}
	code, _, _ = runCLI(t, "", append([]string{"gc", "--execute"}, common...)...)
	if code != ExitUsageConfigAuth {
		t.Fatalf("gc --execute without --yes on non-TTY expected exit 2, got %d", code)
	}
}

func TestCLI_OrderedFilterFlags_NoCommaSplit(t *testing.T) {
	var rules []engine.FilterRule
	inc := &orderedFilterValue{rules: &rules, mode: "include"}
	exc := &orderedFilterValue{rules: &rules, mode: "exclude"}
	if err := inc.Set("keep/**"); err != nil {
		t.Fatal(err)
	}
	if err := exc.Set("*.tmp"); err != nil {
		t.Fatal(err)
	}
	if err := inc.Set("a,b.txt"); err != nil {
		t.Fatal(err)
	}
	if len(rules) != 3 {
		t.Fatalf("expected 3 rules (no comma split), got %+v", rules)
	}
	if !rules[0].Include || rules[0].Pattern != "keep/**" ||
		rules[1].Include || rules[1].Pattern != "*.tmp" ||
		!rules[2].Include || rules[2].Pattern != "a,b.txt" {
		t.Fatalf("rule ordering/pattern mismatch: %+v", rules)
	}
}

func TestCLI_LocalStoreIsolation(t *testing.T) {
	root := t.TempDir()
	rc1 := &rootContext{gf: &globalFlags{localStore: filepath.Join(root, "a"), stateDir: filepath.Join(root, "s")}}
	rc2 := &rootContext{gf: &globalFlags{localStore: filepath.Join(root, "b"), stateDir: filepath.Join(root, "s")}}
	c1, err := rc1.loadScopedConfig(appProfile{NeedRemote: true})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := rc2.loadScopedConfig(appProfile{NeedRemote: true})
	if err != nil {
		t.Fatal(err)
	}
	if c1.RepoStateDir() == c2.RepoStateDir() {
		t.Fatalf("two distinct --local-store paths collided on %s", c1.RepoStateDir())
	}
}

func TestCLI_ControlRuneSanitization(t *testing.T) {
	got := sanitizeDisplay("evil\x1b[31m.txt")
	if strings.Contains(got, "\x1b") {
		t.Fatalf("expected ESC escaped, got %q", got)
	}
}

func TestCLI_NoSecretFlagsExposed(t *testing.T) {
	code, out, _ := runCLI(t, "", "--help")
	if code != ExitOK {
		t.Fatalf("--help failed code=%d", code)
	}
	if strings.Contains(out, "--token") || strings.Contains(out, "--key ") {
		t.Fatalf("secret flag exposed in --help:\n%s", out)
	}
}
