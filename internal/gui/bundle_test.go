package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedBundleSHA256AndSPAFallback(t *testing.T) {
	sum := sha256.Sum256(embeddedDistZip)
	got := hex.EncodeToString(sum[:])
	if got != PinnedDistSHA256 {
		t.Fatalf("embedded dist.zip SHA-256 mismatch: got %s, want %s", got, PinnedDistSHA256)
	}
	if v := EmbeddedGUIVersion(); v != "1.2.3" {
		t.Fatalf("embedded version = %q, want 1.2.3", v)
	}

	fsys, cleanup, err := OpenBundleFS("")
	if err != nil {
		t.Fatalf("OpenBundleFS: %v", err)
	}
	defer func() { _ = cleanup() }()

	h := NewSPAHandler(fsys)

	// Root serves index.html.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("GET / unexpected: code=%d len=%d", rec.Code, rec.Body.Len())
	}

	// /login without ?url= redirects to auto-attach same-origin ?url= (no secrets).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/login?url=") {
		t.Fatalf("GET /login redirect unexpected: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Client-side route with ?url= falls back to index.html.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login?url=http://127.0.0.1:8080", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("GET /login?url=... fallback unexpected: code=%d", rec.Code)
	}

	// POST to static handler rejected.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / code = %d, want 405", rec.Code)
	}
}

func TestParseRCPathAndLocalJail(t *testing.T) {
	cases := []struct {
		fs, remote string
		wantVault  bool
		wantPath   string
		wantErr    bool
	}{
		{"ghdrive:", "", true, "", false},
		{"ghdrive:", "photos/a.jpg", true, "photos/a.jpg", false},
		{"ghdrive:photos", "a.jpg", true, "photos/a.jpg", false},
		{"ghdrive:/", "/dir/", true, "dir", false},
		{"", "a/b", true, "a/b", false},
		{"ghdrive:", "../secret", false, "", true},
		{"ghdrive:photos", "../../etc/passwd", false, "", true},
		{"/tmp/local", "sub/file.txt", false, filepath.Join("/tmp/local", "sub/file.txt"), false},
	}
	for _, tc := range cases {
		got, err := ParseRCPath(tc.fs, tc.remote)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseRCPath(%q,%q) expected error, got %+v", tc.fs, tc.remote, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseRCPath(%q,%q) unexpected err: %v", tc.fs, tc.remote, err)
			continue
		}
		if got.IsVault != tc.wantVault || got.Path != tc.wantPath {
			t.Errorf("ParseRCPath(%q,%q) = %+v, want vault=%v path=%q", tc.fs, tc.remote, got, tc.wantVault, tc.wantPath)
		}
	}

	// Disabled jail rejects all local paths.
	disabled, err := NewLocalJail("", nil)
	if err != nil {
		t.Fatalf("NewLocalJail disabled: %v", err)
	}
	if _, err := disabled.Resolve("/etc/passwd"); err != ErrLocalDisabled {
		t.Fatalf("disabled jail Resolve = %v, want ErrLocalDisabled", err)
	}

	// Enabled jail allows subpath, blocks escape, symlink, and denied dirs.
	root := t.TempDir()
	denyDir := filepath.Join(root, "secret_cfg")
	if err := os.MkdirAll(denyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	okFile := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(okFile, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "escape_link")
	_ = os.Symlink(filepath.Join(t.TempDir(), "other"), linkPath)

	jail, err := NewLocalJail(root, []string{denyDir})
	if err != nil {
		t.Fatalf("NewLocalJail: %v", err)
	}
	if _, err := jail.Resolve(okFile); err != nil {
		t.Fatalf("jail allowed file rejected: %v", err)
	}
	if _, err := jail.Resolve(filepath.Join(denyDir, "config.env")); err != ErrLocalDenied {
		t.Fatalf("jail deny dir = %v, want ErrLocalDenied", err)
	}
	if _, err := jail.Resolve(filepath.Join(root, "..", "escape")); err != ErrLocalDenied {
		t.Fatalf("jail traversal = %v, want ErrLocalDenied", err)
	}
	if _, err := jail.Resolve(linkPath); err != ErrLocalDenied {
		t.Fatalf("jail symlink = %v, want ErrLocalDenied", err)
	}
}
