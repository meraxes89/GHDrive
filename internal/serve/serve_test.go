package serve

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

func setupServeFixture(t *testing.T) (*engine.Engine, *manifest.Index, *manifest.Manager) {
	t.Helper()
	storeDir := t.TempDir()
	stateDir := t.TempDir()
	cacheDir := t.TempDir()
	srcDir := t.TempDir()

	store, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	_, kr, err := manifest.InitVault(context.Background(), store, []byte("test-passphrase"), crypto.KDFParams{
		Time:      2,
		MemoryKiB: 32 * 1024,
		Threads:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kr.Close() })

	idx, err := manifest.OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	mgr := &manifest.Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idx,
		StateDir: stateDir,
		DeviceID: "dev1",
	}
	alloc, err := volume.NewAllocator(store, volume.AllocatorConfig{DeviceID: "dev1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := alloc.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	po := pack.DefaultOptions()
	po.TempDir = cacheDir
	eng, err := engine.NewEngine(engine.EngineDeps{
		Config:   &config.Config{StateDir: stateDir, CacheDir: cacheDir, DeviceID: "dev1"},
		Keyring:  kr,
		Store:    store,
		Manifest: mgr,
		Alloc:    alloc,
		PackOpts: po,
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = os.MkdirAll(filepath.Join(srcDir, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, "docs", "evil.html"), []byte("<script>alert(1)</script>"), 0o600)
	_ = os.WriteFile(filepath.Join(srcDir, "docs", "note.txt"), []byte("0123456789ABCDEF"), 0o600)
	if _, err := eng.Push(context.Background(), engine.PushOptions{LocalRoot: srcDir, SyncFirst: engine.BoolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	return eng, idx, mgr
}

func TestServe_NonLoopbackRequiresAuth(t *testing.T) {
	if _, err := NewServer(Config{Addr: "0.0.0.0:8080"}, nil, nil, nil); err == nil {
		t.Fatal("expected error binding 0.0.0.0 without auth or --allow-no-auth")
	}
	if _, err := NewServer(Config{Addr: "0.0.0.0:8080", AllowNoAuth: true}, nil, nil, nil); err != nil {
		t.Fatalf("expected AllowNoAuth to succeed, got %v", err)
	}
}

func TestServe_HTTP_XSS_DNSRebind_Auth_Range(t *testing.T) {
	eng, idx, mgr := setupServeFixture(t)
	srv, err := NewServer(Config{
		Mode: ModeHTTP,
		Addr: "127.0.0.1:8080",
		User: "alice",
		Pass: config.NewSecret("secret"),
	}, eng, idx, mgr)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	h := srv.Handler()

	// 1. DNS rebinding rejected with 403.
	req := httptest.NewRequest(http.MethodGet, "http://attacker.example/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DNS rebind status=%d want 403", rec.Code)
	}

	// 2. Unauthenticated request rejected with 401.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-auth status=%d want 401", rec.Code)
	}

	// 3. Root listing renders embedded UI with implicit dir "docs".
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	req.SetBasicAuth("alice", "secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "docs/") {
		t.Fatalf("root listing code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 4. HTML file forced sandbox + attachment + nosniff.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/docs/evil.html", nil)
	req.SetBasicAuth("alice", "secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("missing CSP sandbox: %q", rec.Header().Get("Content-Security-Policy"))
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("missing attachment disposition: %q", rec.Header().Get("Content-Disposition"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}

	// 5. HTTP Range scrubbing returns 206 Partial Content.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/docs/note.txt", nil)
	req.SetBasicAuth("alice", "secret")
	req.Header.Set("Range", "bytes=4-9")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusPartialContent || string(body) != "456789" {
		t.Fatalf("range code=%d body=%q want 206 '456789'", rec.Code, body)
	}
}

func TestServe_WebDAV_PropfindAndReadOnly(t *testing.T) {
	eng, idx, mgr := setupServeFixture(t)
	srv, err := NewServer(Config{
		Mode: ModeWebDAV,
		Addr: "127.0.0.1:8080",
	}, eng, idx, mgr)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	h := srv.Handler()

	// OPTIONS advertises DAV: 1 and MS-Author-Via: DAV.
	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("DAV") != "1" || rec.Header().Get("MS-Author-Via") != "DAV" {
		t.Fatalf("bad OPTIONS headers: DAV=%q MS=%q", rec.Header().Get("DAV"), rec.Header().Get("MS-Author-Via"))
	}

	// Missing Depth (defaults to infinity) -> 403 propfind-finite-depth.
	req = httptest.NewRequest("PROPFIND", "http://127.0.0.1:8080/", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "propfind-finite-depth") {
		t.Fatalf("missing Depth status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Depth: 1 returns 207 multistatus XML with implicit directory docs/.
	req = httptest.NewRequest("PROPFIND", "http://127.0.0.1:8080/", nil)
	req.Header.Set("Depth", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMultiStatus || !strings.Contains(rec.Body.String(), "<D:href>/docs/</D:href>") {
		t.Fatalf("PROPFIND Depth:1 status=%d body=%q", rec.Code, rec.Body.String())
	}

	// PUT rejected with 405.
	req = httptest.NewRequest(http.MethodPut, "http://127.0.0.1:8080/new.txt", strings.NewReader("nope"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT status=%d want 405", rec.Code)
	}
}
