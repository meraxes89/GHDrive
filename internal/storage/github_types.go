package storage

import (
	"log/slog"
	"time"
)

const (
	githubAPIVersion    = "2022-11-28"
	defaultAPITimeout   = 30 * time.Second
	defaultIdleTimeout  = 60 * time.Second
	maxAssetPages       = 20
	maxReleasePages     = 1000
	drainErrorLimitByte = 32 * 1024
	bulkSocketBufBytes  = 256 * 1024
	maxETagCacheEntries = 64
)

type etagPageEntry struct {
	etag     string
	nextURL  string
	releases []ghRelease
}

// GitHubOptions configures GitHubReleaseStore. Zero values use safe defaults.
type GitHubOptions struct {
	MaxRetries       int
	StarterZombieTTL time.Duration
	APITimeout       time.Duration
	IdleTimeout      time.Duration
	MaxCachedVolumes int
	MaxCachedAssets  int
	TPSLimit         float64 // Proactive API transactions/sec (0 = unlimited)
	TPSLimitBurst    int     // Burst tokens for TPSLimit (default 1, clamped [1, 100])
	Clock            clock
	AllowInsecureCDN bool // For httptest non-loopback mocks only.
	Logger           *slog.Logger
}

// RepoInfo holds read-only repository visibility and permission metadata.
type RepoInfo struct {
	Private  bool
	Archived bool
	CanPush  bool
}

type ghRelease struct {
	ID        int64     `json:"id"`
	TagName   string    `json:"tag_name"`
	CreatedAt time.Time `json:"created_at"`
	Assets    []ghAsset `json:"assets"`
}

func (r ghRelease) toVolumeInfo() VolumeInfo {
	count := 0
	for _, a := range r.Assets {
		if a.State == "uploaded" {
			count++
		}
	}
	return VolumeInfo{
		Tag:        r.TagName,
		ID:         r.ID,
		AssetCount: count,
		CreatedAt:  r.CreatedAt.UTC(),
	}
}

type ghAsset struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (a ghAsset) toAssetInfo(volumeTag string) AssetInfo {
	return AssetInfo{
		VolumeTag: volumeTag,
		Name:      a.Name,
		ID:        a.ID,
		Size:      a.Size,
		UpdatedAt: a.UpdatedAt.UTC(),
	}
}
