package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
)

// GitHubReleaseStore implements BlobStore over GitHub Releases by composing
// a dedicated ghTransport (control/data plane HTTP, pacing, ETag cache, retries)
// with bounded LRU metadata caching and zombie-safe idempotent upload logic.
type GitHubReleaseStore struct {
	owner string
	repo  string

	tr    *ghTransport
	cache *metadataCache
	sf    *singleflight

	starterZombieTTL time.Duration
	logger           *slog.Logger

	bytesUploaded   atomic.Int64
	bytesDownloaded atomic.Int64
	cacheHits       atomic.Int64
	cacheMisses     atomic.Int64
	zombiesCleaned  atomic.Int64
}

// NewGitHubReleaseStore creates a GitHubReleaseStore from S1 config.Config.
func NewGitHubReleaseStore(cfg config.Config, opts GitHubOptions) (*GitHubReleaseStore, error) {
	if cfg.Owner == "" || cfg.RepoName == "" {
		return nil, fmt.Errorf("%w: missing owner/repo", ErrInvalidInput)
	}
	if cfg.Token.IsEmpty() {
		return nil, fmt.Errorf("%w: missing GitHub token", ErrUnauthorized)
	}
	apiBase := strings.TrimRight(cfg.GitHubAPIBase, "/")
	uploadBase := strings.TrimRight(cfg.GitHubUploadBase, "/")
	apiURL, err := url.Parse(apiBase)
	if err != nil || apiURL.Scheme == "" || apiURL.Host == "" {
		return nil, fmt.Errorf("%w: invalid API base %q", ErrInvalidInput, apiBase)
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	logger = logger.With("component", "storage")

	zombieTTL := opts.StarterZombieTTL
	if zombieTTL <= 0 {
		zombieTTL = DefaultStarterZombieTTL
	}
	clk := opts.Clock
	if clk == nil {
		clk = realClock{}
	}

	return &GitHubReleaseStore{
		owner:            cfg.Owner,
		repo:             cfg.RepoName,
		tr:               newGHTransport(cfg, apiBase, uploadBase, apiURL, opts, clk),
		cache:            newMetadataCache(opts.MaxCachedVolumes, opts.MaxCachedAssets, clk.Now),
		sf:               newSingleflight(),
		starterZombieTTL: zombieTTL,
		logger:           logger,
	}, nil
}

func (s *GitHubReleaseStore) Capabilities() Capabilities {
	return Capabilities{
		BackendName:        "github-releases",
		MaxAssetSize:       MaxAssetSizeBytes,
		MaxAssetsPerVolume: DefaultMaxAssetsPerVol,
		SupportsRange:      true,
		ImmutableAssets:    true,
	}
}

// InspectRepo fetches repository visibility, archive status, and push permission.
func (s *GitHubReleaseStore) InspectRepo(ctx context.Context) (RepoInfo, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo))
	resp, body, err := s.tr.doAPI(ctx, laneRead, http.MethodGet, endpoint, nil, "application/vnd.github+json")
	if err != nil {
		return RepoInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return RepoInfo{}, mapHTTPStatus(resp.StatusCode, body)
	}
	var repo struct {
		Private     bool `json:"private"`
		Archived    bool `json:"archived"`
		Permissions *struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(body, &repo); err != nil {
		return RepoInfo{}, fmt.Errorf("decode repo info: %w", err)
	}
	canPush := true
	if repo.Permissions != nil {
		canPush = repo.Permissions.Push
	}
	return RepoInfo{
		Private:  repo.Private,
		Archived: repo.Archived,
		CanPush:  canPush,
	}, nil
}

func (s *GitHubReleaseStore) VerifyAccess(ctx context.Context) error {
	info, err := s.InspectRepo(ctx)
	if err != nil {
		return err
	}
	if info.Archived {
		return fmt.Errorf("%w: repository %s/%s is archived", ErrUnauthorized, s.owner, s.repo)
	}
	if !info.CanPush {
		return fmt.Errorf("%w: token lacks push permission on %s/%s", ErrUnauthorized, s.owner, s.repo)
	}
	return nil
}

func (s *GitHubReleaseStore) Stats() Stats {
	return Stats{
		APICalls:        s.tr.apiCalls.Load(),
		CDNRequests:     s.tr.cdnRequests.Load(),
		BytesUploaded:   s.bytesUploaded.Load(),
		BytesDownloaded: s.bytesDownloaded.Load(),
		Retries:         s.tr.retries.Load(),
		RateLimitWaits:  s.tr.pacer.rateLimitWaits.Load(),
		CacheHits:       s.cacheHits.Load(),
		CacheMisses:     s.cacheMisses.Load(),
		ZombiesCleaned:  s.zombiesCleaned.Load(),
	}
}

func (s *GitHubReleaseStore) Close() error {
	s.tr.close()
	return nil
}
