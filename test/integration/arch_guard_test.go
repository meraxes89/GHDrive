package integration

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestArchGuard_PureGoZeroCGO(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", "{{join .Imports \"\\n\"}}", "-deps", "./cmd/ghdrive")
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0")
	cmd.Dir = repoRoot(t)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list -deps failed: %v\n%s", err, errBuf.String())
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(line) == "C" {
			t.Fatalf("forbidden CGO pseudo-package \"C\" imported under CGO_ENABLED=0")
		}
	}
}

func TestArchGuard_NoSecretCLIFlags(t *testing.T) {
	cmd := exec.Command("go", "run", "./cmd/ghdrive", "--help")
	cmd.Dir = repoRoot(t)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("ghdrive --help failed: %v\n%s", err, out.String())
	}
	help := out.String()
	for _, bad := range []string{"--token", "--key ", "--passphrase"} {
		if strings.Contains(help, bad) {
			t.Fatalf("secret flag %q leaked in --help output", bad)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("go", "env", "GOMOD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go env GOMOD: %v", err)
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == "/dev/null" {
		t.Fatalf("unable to locate go.mod")
	}
	idx := strings.LastIndex(mod, "/")
	if idx < 0 {
		return "."
	}
	return mod[:idx]
}
