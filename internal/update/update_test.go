package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func buildTarGz(t *testing.T, name string, data []byte, typeFlag byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o755,
		Size:     int64(len(data)),
		Typeflag: typeFlag,
	}
	if typeFlag == tar.TypeSymlink {
		hdr.Size = 0
		hdr.Linkname = "/etc/passwd"
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if typeFlag == tar.TypeReg {
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSelfUpdate_VerifySwapAndGuards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX symlink target test")
	}
	assetName, binName, err := ExpectedAssetName("v1.2.0", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := []byte("#!/bin/sh\necho fake-ghdrive-1.2.0\n")
	archBytes := buildTarGz(t, binName, fakeBin, tar.TypeReg)
	sum := sha256.Sum256(archBytes)
	goodSums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), assetName)
	badSums := fmt.Sprintf("%064x  %s\n", 1, assetName)

	sumsBody := goodSums
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/meraxes89/GHDrive/releases/latest":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v1.2.0",
				Assets: []ghAsset{
					{Name: assetName, BrowserDownloadURL: srv.URL + "/dl/" + assetName},
					{Name: "SHA256SUMS.txt", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS.txt"},
				},
			})
		case "/dl/" + assetName:
			_, _ = w.Write(archBytes)
		case "/dl/SHA256SUMS.txt":
			_, _ = w.Write([]byte(sumsBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	realExe := filepath.Join(dir, "ghdrive-real")
	if err := os.WriteFile(realExe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkExe := filepath.Join(dir, "ghdrive")
	if err := os.Symlink(realExe, linkExe); err != nil {
		t.Fatal(err)
	}

	// Bad checksum -> ErrChecksumMismatch, original intact.
	sumsBody = badSums
	_, err = Run(context.Background(), Options{
		CurrentVersion: "v1.0.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		APIBase:        srv.URL,
		ExePath:        linkExe,
		SkipSelfTest:   true,
	})
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}

	// Downgrade blocked without --allow-downgrade.
	sumsBody = goodSums
	_, err = Run(context.Background(), Options{
		CurrentVersion: "v2.0.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		APIBase:        srv.URL,
		ExePath:        linkExe,
		SkipSelfTest:   true,
	})
	if !errors.Is(err, ErrDowngradeBlocked) {
		t.Fatalf("expected ErrDowngradeBlocked, got %v", err)
	}

	// Valid update swaps symlink target atomically.
	res, err := Run(context.Background(), Options{
		CurrentVersion: "v1.0.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		APIBase:        srv.URL,
		ExePath:        linkExe,
		SkipSelfTest:   true,
	})
	if err != nil {
		t.Fatalf("Run valid update: %v", err)
	}
	if !res.Installed {
		t.Fatal("expected Installed=true")
	}
	gotBytes, err := os.ReadFile(realExe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, fakeBin) {
		t.Fatalf("target binary not updated: got %q", gotBytes)
	}
}

func TestExtractArchive_RejectsSymlinkAndTraversal(t *testing.T) {
	dir := t.TempDir()
	symArch := filepath.Join(dir, "sym.tar.gz")
	if err := os.WriteFile(symArch, buildTarGz(t, "ghdrive", nil, tar.TypeSymlink), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractBinary(symArch, dir, "ghdrive"); !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("expected ErrUnsafeArchive for symlink, got %v", err)
	}

	slipArch := filepath.Join(dir, "slip.tar.gz")
	if err := os.WriteFile(slipArch, buildTarGz(t, "../ghdrive", []byte("x"), tar.TypeReg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractBinary(slipArch, dir, "ghdrive"); !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("expected ErrUnsafeArchive for traversal, got %v", err)
	}
}

func TestValidateURL_BlocksHostileHosts(t *testing.T) {
	if err := validateURL("https://evil.example.com/ghdrive.tar.gz", false, DefaultAPIBase); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked, got %v", err)
	}
	if err := validateURL("http://github.com/a", false, DefaultAPIBase); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked for http, got %v", err)
	}
	if err := validateURL("https://objects.githubusercontent.com/blob", false, DefaultAPIBase); err != nil {
		t.Fatalf("expected allowed host to pass, got %v", err)
	}
}
