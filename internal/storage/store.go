package storage

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	MaxAssetSizeBytes       int64 = 2 * 1024 * 1024 * 1024 // 2 GiB GitHub hard limit
	DefaultMaxAssetsPerVol  int   = 1000                   // GitHub hard cap (S6 rolls over at 950)
	MaxErrorBodyBytes       int64 = 64 * 1024              // Cap error body reads to prevent OOM
	MaxAPIBodyBytes         int64 = 64 * 1024 * 1024       // Cap 2xx API JSON body reads (multi-release asset lists)
	DefaultStarterZombieTTL       = 15 * time.Minute
)

var (
	volumeTagRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	assetNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)
)

// Capabilities reports static backend limits for S6/S7 planning.
type Capabilities struct {
	BackendName        string
	MaxAssetSize       int64
	MaxAssetsPerVolume int
	SupportsRange      bool
	ImmutableAssets    bool
}

// VolumeInfo describes a storage volume (GitHub Release or LocalFS directory).
type VolumeInfo struct {
	Tag        string
	ID         int64
	AssetCount int // Committed ("uploaded") assets only.
	CreatedAt  time.Time
}

// AssetInfo describes a committed immutable asset inside a volume.
type AssetInfo struct {
	VolumeTag string
	Name      string
	ID        int64
	Size      int64
	UpdatedAt time.Time
}

// RangeInfo describes the exact byte span returned by GetRange.
type RangeInfo struct {
	Start     int64 // Always equals requested start.
	End       int64 // Inclusive last byte offset (clamped at TotalSize-1).
	Length    int64 // Exact bytes available (End - Start + 1).
	TotalSize int64 // Total asset size (-1 if unreported).
}

// PutOptions configures an immutable asset upload.
type PutOptions struct {
	// Size is the exact byte length. Must satisfy 0 < Size <= MaxAssetSizeBytes.
	Size        int64
	ContentType string // Defaults to "application/octet-stream".
	// OnRetry is invoked before rewinding and retrying a failed upload attempt.
	OnRetry func(attempt int, wait time.Duration, err error)
}

// Stats is an atomic point-in-time snapshot of transport and cache telemetry.
type Stats struct {
	APICalls        int64
	CDNRequests     int64
	BytesUploaded   int64
	BytesDownloaded int64
	Retries         int64
	RateLimitWaits  int64
	CacheHits       int64
	CacheMisses     int64
	ZombiesCleaned  int64
}

// BlobStore is the frozen storage seam consumed by S5, S6, S7, and S8.
type BlobStore interface {
	Capabilities() Capabilities
	VerifyAccess(ctx context.Context) error
	EnsureVolume(ctx context.Context, volumeTag string) (VolumeInfo, error)
	ListVolumes(ctx context.Context, prefix string) ([]VolumeInfo, error)
	DeleteVolume(ctx context.Context, volumeTag string) error
	List(ctx context.Context, volumeTag string) ([]AssetInfo, error)
	Head(ctx context.Context, volumeTag, name string) (AssetInfo, error)
	Put(ctx context.Context, volumeTag, name string, body io.ReadSeeker, opts PutOptions) (AssetInfo, error)
	Get(ctx context.Context, volumeTag, name string) (io.ReadCloser, AssetInfo, error)
	GetRange(ctx context.Context, volumeTag, name string, start, end int64) (io.ReadCloser, RangeInfo, error)
	Delete(ctx context.Context, volumeTag, name string) error
	Stats() Stats
	Close() error
}

// ValidateVolumeTag enforces strict Git-ref-safe ASCII tags.
func ValidateVolumeTag(tag string) error {
	if !volumeTagRe.MatchString(tag) || strings.Contains(tag, "..") || strings.HasSuffix(tag, ".") || strings.HasSuffix(tag, ".lock") {
		return fmt.Errorf("%w: volume tag %q", ErrInvalidName, tag)
	}
	return nil
}

// ValidateAssetName enforces strict ASCII names that GitHub Releases will not
// silently rewrite and that cannot traverse paths in LocalFSStore.
func ValidateAssetName(name string) error {
	if !assetNameRe.MatchString(name) || strings.Contains(name, "..") || strings.HasPrefix(name, ".tmp-") {
		return fmt.Errorf("%w: asset name %q", ErrInvalidName, name)
	}
	return nil
}

func validatePutInputs(volumeTag, name string, body io.ReadSeeker, opts PutOptions) error {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return err
	}
	if err := ValidateAssetName(name); err != nil {
		return err
	}
	if body == nil {
		return fmt.Errorf("%w: nil upload body", ErrInvalidInput)
	}
	if opts.Size <= 0 {
		return fmt.Errorf("%w: asset size must be > 0 (got %d)", ErrInvalidInput, opts.Size)
	}
	if opts.Size > MaxAssetSizeBytes {
		return fmt.Errorf("%w: size %d exceeds %d", ErrAssetTooLarge, opts.Size, MaxAssetSizeBytes)
	}
	return nil
}

func validateRangeInputs(volumeTag, name string, start, end int64) error {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return err
	}
	if err := ValidateAssetName(name); err != nil {
		return err
	}
	if start < 0 || end < start {
		return fmt.Errorf("%w: invalid range [%d, %d]", ErrInvalidInput, start, end)
	}
	return nil
}
