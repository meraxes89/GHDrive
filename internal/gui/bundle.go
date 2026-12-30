package gui

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"fmt"
	iofs "io/fs"
	"net/http"
	"os"
	"path"
	"strings"
)

//go:embed dist.zip
var embeddedDistZip []byte

//go:embed dist.tag
var embeddedDistTag string

// PinnedDistSHA256 is the verified SHA-256 digest of the vendored rclone-web v1.2.3 dist.zip.
const PinnedDistSHA256 = "629dfafc7f6a478442fa1df1928b67881276ab74c1ba4027310f5dd8879d23a1"

// EmbeddedGUIVersion returns the version string of the vendored rclone-web bundle.
func EmbeddedGUIVersion() string {
	return strings.TrimSpace(embeddedDistTag)
}

// OpenBundleFS opens either the embedded dist.zip (when overridePath is empty)
// or an external directory / .zip archive for local UI iteration.
func OpenBundleFS(overridePath string) (iofs.FS, func() error, error) {
	noop := func() error { return nil }
	if strings.TrimSpace(overridePath) == "" {
		zr, err := zip.NewReader(bytes.NewReader(embeddedDistZip), int64(len(embeddedDistZip)))
		if err != nil {
			return nil, nil, fmt.Errorf("gui: open embedded dist.zip: %w", err)
		}
		if _, err := iofs.Stat(zr, "index.html"); err != nil {
			return nil, nil, fmt.Errorf("gui: embedded dist.zip missing index.html: %w", err)
		}
		return zr, noop, nil
	}

	info, err := os.Stat(overridePath)
	if err != nil {
		return nil, nil, fmt.Errorf("gui: stat --gui-path %q: %w", overridePath, err)
	}
	if info.IsDir() {
		fsys := os.DirFS(overridePath)
		if _, err := iofs.Stat(fsys, "index.html"); err != nil {
			return nil, nil, fmt.Errorf("gui: directory %q missing index.html: %w", overridePath, err)
		}
		return fsys, noop, nil
	}
	if info.Mode().IsRegular() && strings.HasSuffix(strings.ToLower(overridePath), ".zip") {
		zr, err := zip.OpenReader(overridePath)
		if err != nil {
			return nil, nil, fmt.Errorf("gui: open zip %q: %w", overridePath, err)
		}
		if _, err := iofs.Stat(zr, "index.html"); err != nil {
			_ = zr.Close()
			return nil, nil, fmt.Errorf("gui: zip %q missing index.html: %w", overridePath, err)
		}
		return zr, zr.Close, nil
	}
	return nil, nil, fmt.Errorf("gui: --gui-path must be a directory or .zip file: %q", overridePath)
}

// mobileResponsiveCSS patches upstream rclone-web v1.2.3 desktop-first layout
// on narrow portrait phones (<= 768px) and touch devices without modifying dist.zip.
const mobileResponsiveCSS = `<style id="ghdrive-mobile-fix">
@media (hover: none), (max-width: 768px) {
  table td .opacity-0 {
    opacity: 1 !important;
  }
  table td:last-child button {
    min-width: 28px;
    min-height: 28px;
  }
}
@media (max-width: 768px) {
  nav, header { overflow-x: auto; -webkit-overflow-scrolling: touch; }
  table { display: block; width: 100%; overflow-x: auto; -webkit-overflow-scrolling: touch; white-space: nowrap; }
  table thead, table tbody { display: table; width: max-content; min-width: 560px; }
  table th, table td { min-width: 80px; }
  table th:first-child, table td:first-child { min-width: 180px; max-width: 260px; white-space: normal; word-break: break-word; }
  table th:last-child, table td:last-child { min-width: 120px; }
}
</style>`

// NewSPAHandler returns an http.Handler that serves static bundle files and
// falls back to index.html for client-side routes (e.g. /login, /remotes/*).
func NewSPAHandler(srcFS iofs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(srcFS))
	serveIndex := func(w http.ResponseWriter) {
		raw, err := iofs.ReadFile(srcFS, "index.html")
		if err != nil {
			http.Error(w, "missing index.html", http.StatusInternalServerError)
			return
		}
		patched := strings.Replace(string(raw), "</head>", mobileResponsiveCSS+"\n</head>", 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(patched))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if clean == "" || clean == "." {
			clean = "index.html"
		}
		// rclone-web v1.2.3 has no URL input field on /login and requires ?url=.
		// Auto-attach the same-origin URL (never any password/secret).
		if clean == "login" && r.URL.Query().Get("url") == "" {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			q := r.URL.Query()
			q.Set("url", scheme+"://"+r.Host)
			http.Redirect(w, r, "/login?"+q.Encode(), http.StatusFound)
			return
		}
		if clean == "index.html" {
			serveIndex(w)
			return
		}
		if info, err := iofs.Stat(srcFS, clean); err == nil && !info.IsDir() {
			if strings.HasPrefix(clean, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			fileServer.ServeHTTP(w, r)
			return
		}
		// SPA fallback: serve index.html with mobile CSS shim.
		serveIndex(w)
	})
}
