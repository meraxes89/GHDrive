package integration

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	maxGoFileLOC     = 500
	maxStructMethods = 18
)

// maxLOCAllowlist is a shrink-only ratchet for files exceeding maxGoFileLOC.
// Refactored files must be removed; untouched Tier 3 files must not grow.
var maxLOCAllowlist = map[string]int{
	"internal/storage/github.go":    1331,
	"internal/manifest/index.go":    1320,
	"internal/manifest/sync.go":     1136,
	"internal/engine/uploader.go":   1123,
	"internal/progress/renderer.go": 1100,
	"internal/cli/wizard.go":        1085,
	"internal/engine/engine.go":     980,
	"internal/manifest/codec.go":    932,
	"internal/engine/downloader.go": 633,
	"internal/volume/gc.go":         565,
	"internal/logx/handler.go":      544,
	"internal/gui/rc_fs.go":         537,
	"internal/gui/rc_server.go":     515,
}

// maxMethodAllowlist is a shrink-only ratchet for concrete structs exceeding maxStructMethods.
var maxMethodAllowlist = map[string]int{
	"internal/manifest.Index":             38,
	"internal/gui.Server":                 27,
	"internal/storage.GitHubReleaseStore": 25,
	"internal/manifest.Manager":           23,
	"internal/engine.Engine":              19,
}

// pureFileForbiddenImports enforces structural isolation boundaries for decomposed modules.
var pureFileForbiddenImports = map[string][]string{
	"internal/gui/vault_service.go":        {"net/http"},
	"internal/progress/renderer_layout.go": {"sync", "io", "os"},
	"internal/storage/gh_transport.go":     {"internal/manifest", "internal/engine"},
}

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

func TestArchGuard_LOCAndMethodRatchet(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	methodCounts := map[string]int{}

	for _, topDir := range []string{"cmd", "internal"} {
		absTop := filepath.Join(root, topDir)
		err := filepath.WalkDir(absTop, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)

			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			loc := bytes.Count(data, []byte{'\n'})
			if len(data) > 0 && data[len(data)-1] != '\n' {
				loc++
			}
			limit := maxGoFileLOC
			if allowed, ok := maxLOCAllowlist[rel]; ok {
				limit = allowed
			}
			if loc > limit {
				t.Errorf("[loc-ratchet] %s has %d LOC (limit %d)", rel, loc, limit)
			}

			fileAST, err := parser.ParseFile(fset, path, data, parser.ImportsOnly)
			if err != nil {
				return err
			}
			if forbidden, ok := pureFileForbiddenImports[rel]; ok {
				for _, imp := range fileAST.Imports {
					impPath := strings.Trim(imp.Path.Value, `"`)
					for _, bad := range forbidden {
						if impPath == bad || strings.HasSuffix(impPath, "/"+bad) {
							t.Errorf("[import-boundary] %s must not import %q", rel, impPath)
						}
					}
				}
			}

			fullAST, err := parser.ParseFile(fset, path, data, 0)
			if err != nil {
				return err
			}
			pkgDir := filepath.ToSlash(filepath.Dir(rel))
			for _, decl := range fullAST.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
					continue
				}
				recvType := fn.Recv.List[0].Type
				if star, ok := recvType.(*ast.StarExpr); ok {
					recvType = star.X
				}
				if ident, ok := recvType.(*ast.Ident); ok {
					key := pkgDir + "." + ident.Name
					methodCounts[key]++
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", topDir, err)
		}
	}

	for key, count := range methodCounts {
		limit := maxStructMethods
		if allowed, ok := maxMethodAllowlist[key]; ok {
			limit = allowed
		}
		if count > limit {
			t.Errorf("[method-ratchet] %s has %d methods (limit %d)", key, count, limit)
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
