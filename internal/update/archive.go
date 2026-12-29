package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// extractBinary extracts a single regular executable matching targetName from
// a tar.gz or zip archive into dstDir, rejecting path traversal, symlinks,
// hardlinks, and > MaxBinaryBytes bombs.
func extractBinary(archivePath, dstDir, targetName string) (string, error) {
	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractTarGz(archivePath, dstDir, targetName)
	case strings.HasSuffix(lower, ".zip"):
		return extractZip(archivePath, dstDir, targetName)
	default:
		return "", fmt.Errorf("update: unsupported archive format %q", filepath.Base(archivePath))
	}
}

func isSafeEntryName(name string) bool {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return false
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return false
	}
	clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return false
	}
	return true
}

func extractTarGz(archivePath, dstDir, targetName string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("update: invalid gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var foundPath string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("update: invalid tar: %w", err)
		}
		if !isSafeEntryName(hdr.Name) {
			return "", fmt.Errorf("%w: unsafe archive entry %q", ErrUnsafeArchive, hdr.Name)
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return "", fmt.Errorf("%w: archive contains forbidden link %q", ErrUnsafeArchive, hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if path.Base(strings.ReplaceAll(hdr.Name, "\\", "/")) != targetName {
			continue
		}
		if foundPath != "" {
			return "", fmt.Errorf("%w: duplicate binary %q in archive", ErrUnsafeArchive, targetName)
		}
		if hdr.Size > MaxBinaryBytes {
			return "", fmt.Errorf("%w: binary %q exceeds max size %d", ErrUnsafeArchive, targetName, MaxBinaryBytes)
		}
		outPath, err := writeStagedBinary(dstDir, targetName, io.LimitReader(tr, MaxBinaryBytes+1))
		if err != nil {
			return "", err
		}
		foundPath = outPath
	}
	if foundPath == "" {
		return "", fmt.Errorf("update: binary %q not found in archive", targetName)
	}
	return foundPath, nil
}

func extractZip(archivePath, dstDir, targetName string) (string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", fmt.Errorf("update: invalid zip: %w", err)
	}
	defer zr.Close()

	var foundPath string
	for _, zf := range zr.File {
		if !isSafeEntryName(zf.Name) {
			return "", fmt.Errorf("%w: unsafe archive entry %q", ErrUnsafeArchive, zf.Name)
		}
		mode := zf.Mode()
		if mode&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: archive contains forbidden symlink %q", ErrUnsafeArchive, zf.Name)
		}
		if zf.FileInfo().IsDir() {
			continue
		}
		if path.Base(strings.ReplaceAll(zf.Name, "\\", "/")) != targetName {
			continue
		}
		if foundPath != "" {
			return "", fmt.Errorf("%w: duplicate binary %q in archive", ErrUnsafeArchive, targetName)
		}
		if zf.UncompressedSize64 > uint64(MaxBinaryBytes) {
			return "", fmt.Errorf("%w: binary %q exceeds max size %d", ErrUnsafeArchive, targetName, MaxBinaryBytes)
		}
		rc, err := zf.Open()
		if err != nil {
			return "", err
		}
		outPath, werr := writeStagedBinary(dstDir, targetName, io.LimitReader(rc, MaxBinaryBytes+1))
		_ = rc.Close()
		if werr != nil {
			return "", werr
		}
		foundPath = outPath
	}
	if foundPath == "" {
		return "", fmt.Errorf("update: binary %q not found in archive", targetName)
	}
	return foundPath, nil
}

func writeStagedBinary(dstDir, targetName string, r io.Reader) (string, error) {
	tmp, err := os.CreateTemp(dstDir, "."+targetName+".update-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	n, err := io.Copy(tmp, r)
	if err != nil {
		cleanup()
		return "", err
	}
	if n > MaxBinaryBytes {
		cleanup()
		return "", fmt.Errorf("%w: extracted binary exceeds %d bytes", ErrUnsafeArchive, MaxBinaryBytes)
	}
	if n == 0 {
		cleanup()
		return "", fmt.Errorf("%w: extracted binary is empty", ErrUnsafeArchive)
	}
	if err := tmp.Chmod(0o755); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

// lookupChecksum finds the exact "<64hex>  <exactAssetName>" line in SHA256SUMS.txt.
func lookupChecksum(data []byte, assetName string) (string, error) {
	for _, rawLine := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSpace(string(rawLine))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		hash := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		if name != assetName {
			continue
		}
		if len(hash) != 64 {
			return "", fmt.Errorf("%w: invalid sha256 length for %s", ErrChecksumMismatch, assetName)
		}
		for i := 0; i < len(hash); i++ {
			c := hash[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return "", fmt.Errorf("%w: non-hex sha256 for %s", ErrChecksumMismatch, assetName)
			}
		}
		return hash, nil
	}
	return "", fmt.Errorf("%w: checksum for %q not found in SHA256SUMS.txt", ErrChecksumMismatch, assetName)
}
