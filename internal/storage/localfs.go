package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// LocalFSStore is an offline BlobStore backed by directories (<root>/<vol>/<name>)
// enforcing identical immutability, size, volume-capacity, naming, and range
// invariants as GitHubReleaseStore.
type LocalFSStore struct {
	root         string
	maxAssetsVol int

	mu              sync.Mutex
	bytesUploaded   atomic.Int64
	bytesDownloaded atomic.Int64
}

// LocalFSOptions configures LocalFSStore.
type LocalFSOptions struct {
	MaxAssetsPerVolume int // 0 defaults to DefaultMaxAssetsPerVol (1000)
}

// NewLocalFSStore creates a LocalFSStore rooted at rootDir.
func NewLocalFSStore(rootDir string, opts LocalFSOptions) (*LocalFSStore, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("%w: empty LocalFS root directory", ErrInvalidInput)
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create LocalFS root %s: %w", rootDir, err)
	}
	maxAssets := opts.MaxAssetsPerVolume
	if maxAssets <= 0 {
		maxAssets = DefaultMaxAssetsPerVol
	}
	return &LocalFSStore{
		root:         filepath.Clean(rootDir),
		maxAssetsVol: maxAssets,
	}, nil
}

func (s *LocalFSStore) Capabilities() Capabilities {
	return Capabilities{
		BackendName:        "localfs",
		MaxAssetSize:       MaxAssetSizeBytes,
		MaxAssetsPerVolume: s.maxAssetsVol,
		SupportsRange:      true,
		ImmutableAssets:    true,
	}
}

func (s *LocalFSStore) VerifyAccess(_ context.Context) error {
	info, err := os.Stat(s.root)
	if err != nil {
		return fmt.Errorf("%w: stat root %s: %v", ErrNotFound, s.root, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: root %s is not a directory", ErrInvalidInput, s.root)
	}
	return nil
}

func (s *LocalFSStore) EnsureVolume(_ context.Context, volumeTag string) (VolumeInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return VolumeInfo{}, err
	}
	dir := filepath.Join(s.root, volumeTag)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return VolumeInfo{}, err
	}
	return s.volumeInfo(volumeTag)
}

func (s *LocalFSStore) ListVolumes(_ context.Context, prefix string) ([]VolumeInfo, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var out []VolumeInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		if err := ValidateVolumeTag(name); err != nil {
			continue
		}
		vi, err := s.volumeInfo(name)
		if err != nil {
			return nil, err
		}
		out = append(out, vi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tag < out[j].Tag })
	return out, nil
}

func (s *LocalFSStore) DeleteVolume(_ context.Context, volumeTag string) error {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := filepath.Join(s.root, volumeTag)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: volume %s", ErrNotFound, volumeTag)
		}
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		return fmt.Errorf("%w: volume %s still contains %s", ErrVolumeNotEmpty, volumeTag, e.Name())
	}
	return os.RemoveAll(dir)
}

func (s *LocalFSStore) List(_ context.Context, volumeTag string) ([]AssetInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return nil, err
	}
	dir := filepath.Join(s.root, volumeTag)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: volume %s", ErrNotFound, volumeTag)
		}
		return nil, err
	}
	var out []AssetInfo
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, AssetInfo{
			VolumeTag: volumeTag,
			Name:      e.Name(),
			Size:      info.Size(),
			UpdatedAt: info.ModTime().UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *LocalFSStore) Head(_ context.Context, volumeTag, name string) (AssetInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return AssetInfo{}, err
	}
	if err := ValidateAssetName(name); err != nil {
		return AssetInfo{}, err
	}
	p := filepath.Join(s.root, volumeTag, name)
	info, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return AssetInfo{}, fmt.Errorf("%w: %s/%s", ErrNotFound, volumeTag, name)
		}
		return AssetInfo{}, err
	}
	return AssetInfo{
		VolumeTag: volumeTag,
		Name:      name,
		Size:      info.Size(),
		UpdatedAt: info.ModTime().UTC(),
	}, nil
}

func (s *LocalFSStore) Put(_ context.Context, volumeTag, name string, body io.ReadSeeker, opts PutOptions) (AssetInfo, error) {
	if err := validatePutInputs(volumeTag, name, body, opts); err != nil {
		return AssetInfo{}, err
	}
	dir := filepath.Join(s.root, volumeTag)
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return AssetInfo{}, fmt.Errorf("%w: volume %s", ErrNotFound, volumeTag)
		}
		return AssetInfo{}, err
	}

	origin, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return AssetInfo{}, fmt.Errorf("%w: seek current: %v", ErrInvalidInput, err)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return AssetInfo{}, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := body.Seek(origin, io.SeekStart); err != nil {
		_ = tmp.Close()
		return AssetInfo{}, err
	}
	written, err := io.Copy(tmp, io.LimitReader(body, opts.Size))
	if err != nil {
		_ = tmp.Close()
		return AssetInfo{}, err
	}
	if written != opts.Size {
		_ = tmp.Close()
		return AssetInfo{}, fmt.Errorf("%w: body length %d != declared opts.Size %d", ErrInvalidInput, written, opts.Size)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return AssetInfo{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return AssetInfo{}, err
	}
	if err := tmp.Close(); err != nil {
		return AssetInfo{}, err
	}

	dst := filepath.Join(dir, name)
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, err := os.Stat(dst); err == nil {
		return AssetInfo{}, &AlreadyExistsError{
			Existing: AssetInfo{
				VolumeTag: volumeTag,
				Name:      name,
				Size:      existing.Size(),
				UpdatedAt: existing.ModTime().UTC(),
			},
		}
	}

	count, err := s.countCommittedLocked(dir)
	if err != nil {
		return AssetInfo{}, err
	}
	if count >= s.maxAssetsVol {
		return AssetInfo{}, fmt.Errorf("%w: %s has %d assets (cap %d)", ErrVolumeFull, volumeTag, count, s.maxAssetsVol)
	}

	// Prefer atomic os.Link so cross-process immutable writes never overwrite.
	// Fall back to mutex-guarded os.Rename on filesystems/SELinux policies
	// (e.g. Android/Termux) that disallow hard links.
	err = os.Link(tmpPath, dst)
	if err == nil {
		_ = os.Remove(tmpPath)
		cleanupTmp = false
	} else if errors.Is(err, os.ErrExist) {
		info, _ := os.Stat(dst)
		var existing AssetInfo
		existing.VolumeTag = volumeTag
		existing.Name = name
		if info != nil {
			existing.Size = info.Size()
			existing.UpdatedAt = info.ModTime().UTC()
		}
		return AssetInfo{}, &AlreadyExistsError{Existing: existing}
	} else if isLinkUnsupported(err) {
		if err := os.Rename(tmpPath, dst); err != nil {
			return AssetInfo{}, err
		}
		cleanupTmp = false
	} else {
		return AssetInfo{}, err
	}

	if err := syncDir(dir); err != nil {
		return AssetInfo{}, err
	}
	info, err := os.Stat(dst)
	if err != nil {
		return AssetInfo{}, err
	}
	s.bytesUploaded.Add(info.Size())
	return AssetInfo{
		VolumeTag: volumeTag,
		Name:      name,
		Size:      info.Size(),
		UpdatedAt: info.ModTime().UTC(),
	}, nil
}

func (s *LocalFSStore) Get(_ context.Context, volumeTag, name string) (io.ReadCloser, AssetInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return nil, AssetInfo{}, err
	}
	if err := ValidateAssetName(name); err != nil {
		return nil, AssetInfo{}, err
	}
	p := filepath.Join(s.root, volumeTag, name)
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, AssetInfo{}, fmt.Errorf("%w: %s/%s", ErrNotFound, volumeTag, name)
		}
		return nil, AssetInfo{}, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, AssetInfo{}, err
	}
	rc := newIdleTimeoutReader(f, nil, 0, &s.bytesDownloaded)
	return rc, AssetInfo{
		VolumeTag: volumeTag,
		Name:      name,
		Size:      info.Size(),
		UpdatedAt: info.ModTime().UTC(),
	}, nil
}

func (s *LocalFSStore) GetRange(_ context.Context, volumeTag, name string, start, end int64) (io.ReadCloser, RangeInfo, error) {
	if err := validateRangeInputs(volumeTag, name, start, end); err != nil {
		return nil, RangeInfo{}, err
	}
	p := filepath.Join(s.root, volumeTag, name)
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, RangeInfo{}, fmt.Errorf("%w: %s/%s", ErrNotFound, volumeTag, name)
		}
		return nil, RangeInfo{}, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, RangeInfo{}, err
	}
	total := info.Size()
	if start >= total {
		_ = f.Close()
		return nil, RangeInfo{}, fmt.Errorf("%w: start=%d >= size=%d", ErrRangeNotSatisfiable, start, total)
	}
	clampedEnd := end
	if clampedEnd >= total {
		clampedEnd = total - 1
	}
	length := clampedEnd - start + 1
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, RangeInfo{}, err
	}
	rc := &countingLimitCloser{
		r:       io.LimitReader(f, length),
		c:       f,
		counter: &s.bytesDownloaded,
	}
	return rc, RangeInfo{
		Start:     start,
		End:       clampedEnd,
		Length:    length,
		TotalSize: total,
	}, nil
}

func (s *LocalFSStore) Delete(_ context.Context, volumeTag, name string) error {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return err
	}
	if err := ValidateAssetName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := filepath.Join(s.root, volumeTag, name)
	if err := os.Remove(p); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s/%s", ErrNotFound, volumeTag, name)
		}
		return err
	}
	return nil
}

func (s *LocalFSStore) Stats() Stats {
	return Stats{
		BytesUploaded:   s.bytesUploaded.Load(),
		BytesDownloaded: s.bytesDownloaded.Load(),
	}
}

func (s *LocalFSStore) Close() error { return nil }

func (s *LocalFSStore) volumeInfo(tag string) (VolumeInfo, error) {
	dir := filepath.Join(s.root, tag)
	info, err := os.Stat(dir)
	if err != nil {
		return VolumeInfo{}, err
	}
	count, err := s.countCommittedLocked(dir)
	if err != nil {
		return VolumeInfo{}, err
	}
	return VolumeInfo{
		Tag:        tag,
		AssetCount: count,
		CreatedAt:  info.ModTime().UTC(),
	}, nil
}

func (s *LocalFSStore) countCommittedLocked(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".tmp-") {
			n++
		}
	}
	return n, nil
}

func isLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EXDEV)
}

type countingLimitCloser struct {
	r       io.Reader
	c       io.Closer
	counter *atomic.Int64
}

func (c *countingLimitCloser) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.counter != nil {
		c.counter.Add(int64(n))
	}
	return n, err
}

func (c *countingLimitCloser) Close() error {
	return c.c.Close()
}
