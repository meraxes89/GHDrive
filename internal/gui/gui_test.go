package gui

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/bwlimit"
	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/meraxes89/GHDrive/internal/volume"
)

func newTestGUIServer(t *testing.T, mutateCfg func(*Config)) (*Server, string, *manifest.Index) {
	t.Helper()
	root := t.TempDir()
	storeDir := filepath.Join(root, "store")
	stateDir := filepath.Join(root, "state")
	cacheDir := filepath.Join(root, "cache")

	store, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var salt [32]byte
	_, _ = rand.Read(salt[:])
	var master [32]byte
	_, _ = rand.Read(master[:])
	kr, err := crypto.NewKeyring(1, master, salt[:])
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	idx, err := manifest.OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("OpenIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	mgr := &manifest.Manager{
		Store:    store,
		Keyring:  kr,
		Index:    idx,
		StateDir: stateDir,
		DeviceID: "devtest",
	}
	alloc, err := volume.NewAllocator(store, volume.AllocatorConfig{DeviceID: "devtest"})
	if err != nil {
		t.Fatalf("NewAllocator: %v", err)
	}
	if err := alloc.Init(context.Background()); err != nil {
		t.Fatalf("alloc.Init: %v", err)
	}
	cfgObj := &config.Config{
		DeviceID: "devtest",
		StateDir: stateDir,
		CacheDir: cacheDir,
	}
	po := pack.Options{
		ChunkSize:           256 * 1024,
		PackSize:            256 * 1024,
		StandaloneThreshold: 128 * 1024,
		FrameSize:           64 * 1024,
		AlignMinEntry:       32 * 1024,
		AlignGapLimit:       8 * 1024,
		MaxPackEntries:      256,
		MemorySpillBytes:    128 * 1024,
		TempDir:             cacheDir,
	}
	eng, err := engine.NewEngine(engine.EngineDeps{
		Config:   cfgObj,
		Keyring:  kr,
		Store:    store,
		Manifest: mgr,
		Alloc:    alloc,
		PackOpts: po,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	bw, err := bwlimit.NewDualLimiter(0, 0, nil)
	if err != nil {
		t.Fatalf("NewDualLimiter: %v", err)
	}

	pw := "unit-test-secret-password"
	cfg := Config{
		Addr:           "127.0.0.1:0",
		User:           "ghdrive",
		Pass:           config.NewSecret(pw),
		ReadWrite:      true,
		CacheDir:       cacheDir,
		CoalesceWindow: 40 * time.Millisecond,
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	srv, err := NewServer(cfg, Deps{
		Engine:   eng,
		Manifest: mgr,
		Index:    idx,
		Store:    store,
		BW:       bw,
		SyncGuarded: func(ctx context.Context) error {
			return nil
		},
		BuildInfo: BuildMetadata{Version: "test"},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv, pw, idx
}

func rcPost(t *testing.T, srv *Server, pw, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Host = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	if pw != "" {
		req.SetBasicAuth("ghdrive", pw)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestGUISecurityAndDisabledCalls(t *testing.T) {
	srv, pw, _ := newTestGUIServer(t, nil)
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Missing auth -> 401.
	if rec := rcPost(t, srv, "", "/rc/noopauth", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth code = %d, want 401", rec.Code)
	}

	// Hostile Host -> 403 (DNS rebinding guard).
	req := httptest.NewRequest(http.MethodPost, "/rc/noopauth", nil)
	req.Host = "evil.attacker.example"
	req.SetBasicAuth("ghdrive", pw)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("hostile Host code = %d, want 403", rec.Code)
	}

	// Foreign Origin -> 403 (CSRF guard).
	req = httptest.NewRequest(http.MethodPost, "/rc/noopauth", nil)
	req.Host = "127.0.0.1:12345"
	req.Header.Set("Origin", "https://evil.example")
	req.SetBasicAuth("ghdrive", pw)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign Origin code = %d, want 403", rec.Code)
	}

	// core/command -> 501 hard-disabled (never 403, which triggers rclone-web logout).
	if rec := rcPost(t, srv, pw, "/core/command", map[string]any{"command": "version"}); rec.Code != http.StatusNotImplemented {
		t.Fatalf("core/command code = %d, want 501", rec.Code)
	}

	// mount/mount & config/create -> 501.
	for _, ep := range []string{"/mount/mount", "/config/create", "/config/delete"} {
		if rec := rcPost(t, srv, pw, ep, map[string]any{}); rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s code = %d, want 501", ep, rec.Code)
		}
	}

	// config/dump leaks zero secrets.
	rec = rcPost(t, srv, pw, "/config/dump", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config/dump code = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), pw) || strings.Contains(strings.ToLower(rec.Body.String()), "token") {
		t.Fatalf("config/dump leaked sensitive field: %s", rec.Body.String())
	}

	// core/disks empty by default (local FS disabled).
	rec = rcPost(t, srv, pw, "/core/disks", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"disks":[]`) {
		t.Fatalf("core/disks unexpected: %d %s", rec.Code, rec.Body.String())
	}

	// options/set updates bwlimit cleanly, rejects < 1 KiB/s (400) and unknown keys (501).
	if rec := rcPost(t, srv, pw, "/options/set", map[string]any{"main": map[string]any{"BwLimit": "2MiB"}}); rec.Code != http.StatusOK {
		t.Fatalf("options/set valid bwlimit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := rcPost(t, srv, pw, "/options/set", map[string]any{"main": map[string]any{"BwLimit": "100B"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("options/set tiny bwlimit = %d, want 400", rec.Code)
	}
	if rec := rcPost(t, srv, pw, "/options/set", map[string]any{"main": map[string]any{"Other": "x"}}); rec.Code != http.StatusNotImplemented {
		t.Fatalf("options/set unknown key = %d, want 501", rec.Code)
	}
}

func TestGUIReadOnlyBlocksMutations(t *testing.T) {
	srv, pw, _ := newTestGUIServer(t, func(cfg *Config) {
		cfg.ReadWrite = false
	})
	defer func() { _ = srv.Shutdown(context.Background()) }()

	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/operations/mkdir", map[string]any{"fs": "ghdrive:", "remote": "dir"}},
		{"/operations/deletefile", map[string]any{"fs": "ghdrive:", "remote": "a.txt"}},
		{"/operations/purge", map[string]any{"fs": "ghdrive:", "remote": "dir"}},
		{"/operations/movefile", map[string]any{"srcFs": "ghdrive:", "srcRemote": "a", "dstFs": "ghdrive:", "dstRemote": "b"}},
		{"/operations/copyfile", map[string]any{"srcFs": "ghdrive:", "srcRemote": "a", "dstFs": "ghdrive:", "dstRemote": "b"}},
	} {
		rec := rcPost(t, srv, pw, tc.path, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("read-only %s code = %d, want 403", tc.path, rec.Code)
		}
	}
}

func TestGUIUploadCoalescerMutateAndZipDownload(t *testing.T) {
	srv, pw, _ := newTestGUIServer(t, func(cfg *Config) {
		cfg.MaxZipEntries = 20
	})
	addr, err := srv.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Upload 5 files concurrently -> all succeed and appear in operations/list.
	var wg sync.WaitGroup
	errCh := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, err := mw.CreateFormFile("file", fmt.Sprintf("f%d.txt", idx))
			if err != nil {
				errCh <- err
				return
			}
			_, _ = fmt.Fprintf(fw, "hello-%d", idx)
			_ = mw.Close()

			req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://%s/operations/uploadfile?fs=ghdrive:&remote=photos", addr), &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.SetBasicAuth("ghdrive", pw)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(resp.Body)
				errCh <- fmt.Errorf("upload f%d status %d: %s", idx, resp.StatusCode, string(b))
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent upload error: %v", err)
	}

	// Verify operations/list shows all 5 uploaded files.
	rec := rcPost(t, srv, pw, "/operations/list", map[string]any{"fs": "ghdrive:", "remote": "photos"})
	if rec.Code != http.StatusOK {
		t.Fatalf("list code = %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		List []rcListItem `json:"list"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.List) != 5 {
		t.Fatalf("listed %d files, want 5: %+v", len(listResp.List), listResp.List)
	}

	// Verify mkdir, copyfile, movefile, deletefile.
	if rec := rcPost(t, srv, pw, "/operations/mkdir", map[string]any{"fs": "ghdrive:", "remote": "empty_dir"}); rec.Code != http.StatusOK {
		t.Fatalf("mkdir code = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := rcPost(t, srv, pw, "/operations/copyfile", map[string]any{
		"srcFs": "ghdrive:", "srcRemote": "photos/f0.txt",
		"dstFs": "ghdrive:", "dstRemote": "photos/f0_copy.txt",
	}); rec.Code != http.StatusOK {
		t.Fatalf("copyfile code = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := rcPost(t, srv, pw, "/operations/movefile", map[string]any{
		"srcFs": "ghdrive:", "srcRemote": "photos/f0_copy.txt",
		"dstFs": "ghdrive:", "dstRemote": "photos/f0_moved.txt",
	}); rec.Code != http.StatusOK {
		t.Fatalf("movefile code = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := rcPost(t, srv, pw, "/operations/deletefile", map[string]any{
		"fs": "ghdrive:", "remote": "photos/f0_moved.txt",
	}); rec.Code != http.StatusOK {
		t.Fatalf("deletefile code = %d: %s", rec.Code, rec.Body.String())
	}

	// Verify hardened /serve/start ignores client addr & allow_origin and streams valid zip.Store.
	rec = rcPost(t, srv, pw, "/serve/start", map[string]any{
		"type":         "http",
		"fs":           "ghdrive:",
		"addr":         ":0",
		"allow_origin": "*",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("serve/start code = %d: %s", rec.Code, rec.Body.String())
	}
	var serveResp struct {
		ID   string `json:"id"`
		Addr string `json:"addr"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &serveResp); err != nil {
		t.Fatal(err)
	}
	if !IsLoopbackAddr(serveResp.Addr) {
		t.Fatalf("ephemeral serve bound non-loopback: %q", serveResp.Addr)
	}
	defer func() {
		rcPost(t, srv, pw, "/serve/stop", map[string]any{"id": serveResp.ID})
	}()

	// Local path serve/start rejected.
	if rec := rcPost(t, srv, pw, "/serve/start", map[string]any{"fs": "/tmp"}); rec.Code != http.StatusForbidden {
		t.Fatalf("local serve/start code = %d, want 403", rec.Code)
	}

	// Download single file.
	resp, err := http.Get(fmt.Sprintf("http://%s/photos/f1.txt", serveResp.Addr))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(data) != "hello-1" {
		t.Fatalf("file download = %d %q", resp.StatusCode, string(data))
	}

	// Download folder as zip.Store.
	zresp, err := http.Get(fmt.Sprintf("http://%s/photos/?download=zip", serveResp.Addr))
	if err != nil {
		t.Fatal(err)
	}
	zbytes, _ := io.ReadAll(zresp.Body)
	_ = zresp.Body.Close()
	if zresp.StatusCode != http.StatusOK {
		t.Fatalf("zip download status = %d", zresp.StatusCode)
	}
	zr, err := zip.NewReader(bytes.NewReader(zbytes), int64(len(zbytes)))
	if err != nil {
		t.Fatalf("invalid zip: %v", err)
	}
	if len(zr.File) != 5 {
		t.Fatalf("zip entry count = %d, want 5", len(zr.File))
	}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Fatalf("zip entry %s method = %d, want zip.Store", f.Name, f.Method)
		}
	}
}
