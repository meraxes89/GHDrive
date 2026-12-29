package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/netx"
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

// GitHubReleaseStore implements BlobStore over GitHub Releases with strict
// Control Plane / Data Plane separation, AIMD rate-limit pacing, singleflight
// bounded LRU caching, zombie-safe idempotent uploads, and strict Range checks.
type GitHubReleaseStore struct {
	owner      string
	repo       string
	token      config.Secret
	apiBase    string
	uploadBase string
	apiOrigin  string // scheme://host

	apiClient    *http.Client
	uploadClient *http.Client // Multi-TCP HTTP/1.1 client for bulk asset PUTs (avoids H2 head-of-line blocking)
	cdnClient    *http.Client
	pacer        *pacer
	cache        *metadataCache
	sf           *singleflight

	etagMu    sync.Mutex
	etagPages map[string]etagPageEntry
	etagHits  atomic.Int64

	maxRetries       int
	starterZombieTTL time.Duration
	apiTimeout       time.Duration
	idleTimeout      time.Duration
	allowInsecureCDN bool
	logger           *slog.Logger

	apiCalls        atomic.Int64
	cdnRequests     atomic.Int64
	bytesUploaded   atomic.Int64
	bytesDownloaded atomic.Int64
	retries         atomic.Int64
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

	maxConn := cfg.Transfers * 2
	if maxConn < 16 {
		maxConn = 16
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	logger = logger.With("component", "storage")
	newAPITransport := func() *http.Transport {
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           netx.NewDialer(15*time.Second, 30*time.Second).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          maxConn * 2,
			MaxIdleConnsPerHost:   maxConn,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
		netx.ConfigureTransport(tr)
		return tr
	}
	// Bulk data transport disables HTTP/2 multiplexing so each concurrent worker
	// gets its own TCP congestion window on lossy Wi-Fi/mobile networks.
	newBulkTransport := func() *http.Transport {
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           netx.NewDialer(15*time.Second, 30*time.Second).DialContext,
			ForceAttemptHTTP2:     false,
			TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
			MaxIdleConns:          maxConn * 2,
			MaxIdleConnsPerHost:   maxConn,
			WriteBufferSize:       bulkSocketBufBytes,
			ReadBufferSize:        bulkSocketBufBytes,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
		netx.ConfigureTransport(tr)
		return tr
	}

	// Control plane never follows redirects automatically (prevents token leakage
	// and decouples API rate limits/timeouts from CDN data transfers).
	apiClient := &http.Client{
		Transport: newAPITransport(),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// Bulk upload plane also blocks redirects while using dedicated multi-TCP HTTP/1.1 connections.
	uploadClient := &http.Client{
		Transport: newBulkTransport(),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// Data plane has zero access to config.Secret and no blanket Client.Timeout.
	cdnClient := &http.Client{
		Transport: newBulkTransport(),
	}

	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}
	zombieTTL := opts.StarterZombieTTL
	if zombieTTL <= 0 {
		zombieTTL = DefaultStarterZombieTTL
	}
	apiTimeout := opts.APITimeout
	if apiTimeout <= 0 {
		apiTimeout = defaultAPITimeout
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
	}
	clk := opts.Clock
	if clk == nil {
		clk = realClock{}
	}

	p := newPacer(clk)
	if opts.TPSLimit > 0 {
		p.setTPSLimit(opts.TPSLimit, opts.TPSLimitBurst)
	}

	return &GitHubReleaseStore{
		owner:            cfg.Owner,
		repo:             cfg.RepoName,
		token:            cfg.Token,
		apiBase:          apiBase,
		uploadBase:       uploadBase,
		apiOrigin:        strings.ToLower(apiURL.Scheme) + "://" + strings.ToLower(apiURL.Host),
		apiClient:        apiClient,
		uploadClient:     uploadClient,
		cdnClient:        cdnClient,
		pacer:            p,
		cache:            newMetadataCache(opts.MaxCachedVolumes, opts.MaxCachedAssets, clk.Now),
		sf:               newSingleflight(),
		etagPages:        make(map[string]etagPageEntry),
		maxRetries:       maxRetries,
		starterZombieTTL: zombieTTL,
		apiTimeout:       apiTimeout,
		idleTimeout:      idleTimeout,
		allowInsecureCDN: opts.AllowInsecureCDN || cfg.AllowInsecureHTTP,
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

// RepoInfo holds read-only repository visibility and permission metadata.
type RepoInfo struct {
	Private  bool
	Archived bool
	CanPush  bool
}

// InspectRepo fetches repository visibility, archive status, and push permission.
func (s *GitHubReleaseStore) InspectRepo(ctx context.Context) (RepoInfo, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo))
	resp, body, err := s.doAPI(ctx, laneRead, http.MethodGet, endpoint, nil, "application/vnd.github+json")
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

func (s *GitHubReleaseStore) EnsureVolume(ctx context.Context, volumeTag string) (VolumeInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return VolumeInfo{}, err
	}
	if v, ok := s.cache.getVolume(volumeTag); ok {
		s.cacheHits.Add(1)
		return v, nil
	}
	s.cacheMisses.Add(1)

	res, err := s.sf.Do("vol:"+volumeTag, func() (any, error) {
		if v, ok := s.cache.getVolume(volumeTag); ok {
			return v, nil
		}
		v, err := s.getReleaseByTag(ctx, volumeTag)
		if err == nil {
			s.cache.setVolume(v)
			return v, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return VolumeInfo{}, err
		}

		// Create release; handle concurrent 422 already_exists race.
		v, err = s.createRelease(ctx, volumeTag)
		if err != nil {
			if errors.Is(err, ErrAlreadyExists) {
				v2, err2 := s.getReleaseByTag(ctx, volumeTag)
				if err2 != nil {
					return VolumeInfo{}, err2
				}
				s.cache.setVolume(v2)
				return v2, nil
			}
			return VolumeInfo{}, err
		}
		s.cache.setVolume(v)
		return v, nil
	})
	if err != nil {
		return VolumeInfo{}, err
	}
	return res.(VolumeInfo), nil
}

func (s *GitHubReleaseStore) ListVolumes(ctx context.Context, prefix string) ([]VolumeInfo, error) {
	nextURL := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo))
	seenID := make(map[int64]struct{})
	var out []VolumeInfo

	for page := 0; nextURL != "" && page < maxReleasePages; page++ {
		if err := s.validateSameAPIOrigin(nextURL); err != nil {
			return nil, err
		}
		var extra map[string]string
		s.etagMu.Lock()
		cached, hasCached := s.etagPages[nextURL]
		s.etagMu.Unlock()
		if hasCached && cached.etag != "" {
			extra = map[string]string{"If-None-Match": cached.etag}
		}

		resp, body, err := s.doAPIWithHeaders(ctx, laneRead, http.MethodGet, nextURL, nil, "application/vnd.github+json", extra)
		if err != nil {
			return nil, err
		}
		var releases []ghRelease
		var linkNext string
		if resp.StatusCode == http.StatusNotModified && hasCached {
			s.etagHits.Add(1)
			releases = cached.releases
			linkNext = cached.nextURL
		} else {
			if resp.StatusCode != http.StatusOK {
				return nil, mapHTTPStatus(resp.StatusCode, body)
			}
			if err := json.Unmarshal(body, &releases); err != nil {
				return nil, fmt.Errorf("decode releases: %w", err)
			}
			linkNext = parseNextLink(resp.Header.Get("Link"))
			if etag := resp.Header.Get("ETag"); etag != "" {
				s.etagMu.Lock()
				if len(s.etagPages) >= maxETagCacheEntries {
					clear(s.etagPages)
				}
				s.etagPages[nextURL] = etagPageEntry{
					etag:     etag,
					nextURL:  linkNext,
					releases: releases,
				}
				s.etagMu.Unlock()
			}
		}
		for _, rel := range releases {
			if _, dup := seenID[rel.ID]; dup {
				continue
			}
			seenID[rel.ID] = struct{}{}
			vi := rel.toVolumeInfo()
			s.cache.setVolume(vi)
			if prefix == "" || strings.HasPrefix(vi.Tag, prefix) {
				out = append(out, vi)
			}
		}
		nextURL = linkNext
		if nextURL != "" && page == maxReleasePages-1 {
			return nil, fmt.Errorf("releases pagination exceeded max page cap (%d)", maxReleasePages)
		}
	}
	return out, nil
}

func (s *GitHubReleaseStore) DeleteVolume(ctx context.Context, volumeTag string) error {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return err
	}
	vol, err := s.getReleaseByTag(ctx, volumeTag)
	if err != nil {
		return err
	}
	rawAssets, err := s.listRawAssets(ctx, vol.ID)
	if err != nil {
		return err
	}
	for _, a := range rawAssets {
		if a.State == "uploaded" {
			return fmt.Errorf("%w: volume %s still contains %s", ErrVolumeNotEmpty, volumeTag, a.Name)
		}
	}

	delURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), vol.ID)
	resp, body, err := s.doAPI(ctx, laneWrite, http.MethodDelete, delURL, nil, "application/vnd.github+json")
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return mapHTTPStatus(resp.StatusCode, body)
	}
	s.cache.evictVolume(volumeTag)

	// Best-effort cleanup of the orphaned Git tag ref.
	refURL := fmt.Sprintf("%s/repos/%s/%s/git/refs/tags/%s", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), url.PathEscape(volumeTag))
	_, _, _ = s.doAPI(ctx, laneWrite, http.MethodDelete, refURL, nil, "application/vnd.github+json")
	return nil
}

func (s *GitHubReleaseStore) List(ctx context.Context, volumeTag string) ([]AssetInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return nil, err
	}
	if cached, ok := s.cache.getAssets(volumeTag); ok {
		s.cacheHits.Add(1)
		return cached, nil
	}
	s.cacheMisses.Add(1)

	res, err := s.sf.Do("assets:"+volumeTag, func() (any, error) {
		if cached, ok := s.cache.getAssets(volumeTag); ok {
			return cached, nil
		}
		vol, err := s.getReleaseByTag(ctx, volumeTag)
		if err != nil {
			return nil, err
		}
		s.cache.setVolume(vol)

		rawAssets, err := s.listRawAssets(ctx, vol.ID)
		if err != nil {
			return nil, err
		}
		committed := make([]AssetInfo, 0, len(rawAssets))
		for _, a := range rawAssets {
			if a.State != "uploaded" {
				continue
			}
			committed = append(committed, a.toAssetInfo(volumeTag))
		}
		s.cache.setAssets(volumeTag, committed)
		return committed, nil
	})
	if err != nil {
		return nil, err
	}
	return res.([]AssetInfo), nil
}

func (s *GitHubReleaseStore) Head(ctx context.Context, volumeTag, name string) (AssetInfo, error) {
	if err := ValidateVolumeTag(volumeTag); err != nil {
		return AssetInfo{}, err
	}
	if err := ValidateAssetName(name); err != nil {
		return AssetInfo{}, err
	}
	if a, ok := s.cache.getAsset(volumeTag, name); ok {
		s.cacheHits.Add(1)
		return a, nil
	}
	assets, err := s.List(ctx, volumeTag)
	if err != nil {
		return AssetInfo{}, err
	}
	for _, a := range assets {
		if a.Name == name {
			return a, nil
		}
	}
	return AssetInfo{}, fmt.Errorf("%w: %s/%s", ErrNotFound, volumeTag, name)
}

func (s *GitHubReleaseStore) Put(ctx context.Context, volumeTag, name string, body io.ReadSeeker, opts PutOptions) (AssetInfo, error) {
	if err := validatePutInputs(volumeTag, name, body, opts); err != nil {
		return AssetInfo{}, err
	}
	origin, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return AssetInfo{}, fmt.Errorf("%w: seek current: %v", ErrInvalidInput, err)
	}
	contentType := opts.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	vol, err := s.EnsureVolume(ctx, volumeTag)
	if err != nil {
		return AssetInfo{}, err
	}
	releaseID := vol.ID
	var lastErr error
	evictedVol := false

	for attempt := 0; attempt <= s.maxRetries; attempt++ {
		if attempt > 0 {
			s.retries.Add(1)
			if _, err := body.Seek(origin, io.SeekStart); err != nil {
				return AssetInfo{}, err
			}
		}

		isCanary, err := s.pacer.Acquire(ctx, laneWrite)
		if err != nil {
			return AssetInfo{}, err
		}

		uploadURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d/assets?name=%s",
			s.uploadBase, url.PathEscape(s.owner), url.PathEscape(s.repo), releaseID, url.QueryEscape(name))

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, io.LimitReader(body, opts.Size))
		if err != nil {
			if isCanary {
				s.pacer.ReleaseCanary()
			}
			return AssetInfo{}, err
		}
		req.ContentLength = opts.Size
		req.Header.Set("Authorization", "Bearer "+s.token.Expose())
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		req.Header.Set("Content-Type", contentType)

		s.apiCalls.Add(1)
		resp, err := s.uploadClient.Do(req)
		if err != nil {
			lastErr = err
			wait := s.pacer.OnError(isCanary)
			if attempt == s.maxRetries || ctx.Err() != nil {
				return AssetInfo{}, err
			}
			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, wait, err)
			}
			if serr := s.pacer.clock.Sleep(ctx, wait); serr != nil {
				return AssetInfo{}, serr
			}
			continue
		}

		s.pacer.ObserveHeaders(resp.Header)
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		drainAndClose(resp.Body)

		if resp.StatusCode == http.StatusCreated {
			s.pacer.OnSuccess(isCanary)
			var created ghAsset
			if err := json.Unmarshal(respBody, &created); err != nil {
				return AssetInfo{}, fmt.Errorf("decode uploaded asset: %w", err)
			}
			if created.Name != name {
				return AssetInfo{}, fmt.Errorf("%w: server mutated asset name %q -> %q", ErrInvalidName, name, created.Name)
			}
			if created.State != "uploaded" || created.Size != opts.Size {
				return AssetInfo{}, fmt.Errorf("unexpected uploaded asset state=%q size=%d (want %d)", created.State, created.Size, opts.Size)
			}
			ai := created.toAssetInfo(volumeTag)
			s.cache.putAsset(ai)
			s.bytesUploaded.Add(ai.Size)
			return ai, nil
		}

		if resp.StatusCode == http.StatusNotFound && !evictedVol {
			s.pacer.OnSuccess(isCanary)
			evictedVol = true
			s.cache.evictVolume(volumeTag)
			vol, err = s.EnsureVolume(ctx, volumeTag)
			if err != nil {
				return AssetInfo{}, err
			}
			releaseID = vol.ID
			continue
		}

		if resp.StatusCode == http.StatusUnprocessableEntity {
			s.pacer.OnSuccess(isCanary)
			ai, resolved, rerr := s.resolveUploadCollision(ctx, volumeTag, releaseID, name, opts.Size, attempt > 0, respBody)
			if resolved {
				if rerr != nil {
					return AssetInfo{}, rerr
				}
				return ai, nil
			}
			// Zombie deleted — retry immediately (within retry budget).
			lastErr = ErrUploadInProgress
			if attempt == s.maxRetries {
				return AssetInfo{}, ErrUploadInProgress
			}
			continue
		}

		msg := extractGHMessage(respBody)
		if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
			ra := parseRetryAfter(resp.Header, s.pacer.clock.Now())
			wait := s.pacer.OnThrottle(isCanary, ra)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg, Err: ErrRateLimited}
			if attempt == s.maxRetries {
				return AssetInfo{}, lastErr
			}
			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, wait, lastErr)
			}
			continue
		}

		if resp.StatusCode >= 500 && resp.StatusCode < 600 {
			wait := s.pacer.OnError(isCanary)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg}
			if attempt == s.maxRetries {
				return AssetInfo{}, lastErr
			}
			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, wait, lastErr)
			}
			if serr := s.pacer.clock.Sleep(ctx, wait); serr != nil {
				return AssetInfo{}, serr
			}
			continue
		}

		s.pacer.OnSuccess(isCanary)
		return AssetInfo{}, mapHTTPStatus(resp.StatusCode, respBody)
	}
	return AssetInfo{}, lastErr
}

// resolveUploadCollision inspects raw assets after a 422 response.
// Returns (asset, true, err) if terminal (either recovered idempotently or fatal error),
// or (zero, false, nil) if a zombie "starter" asset was deleted and caller should retry.
func (s *GitHubReleaseStore) resolveUploadCollision(
	ctx context.Context,
	volumeTag string,
	releaseID int64,
	name string,
	wantSize int64,
	isRetry bool,
	respBody []byte,
) (AssetInfo, bool, error) {
	msg := extractGHMessage(respBody)
	low := strings.ToLower(msg)
	if strings.Contains(low, "limit") || strings.Contains(low, "maximum") || strings.Contains(low, "1000") {
		return AssetInfo{}, true, fmt.Errorf("%w: %s", ErrVolumeFull, msg)
	}

	rawAssets, err := s.listRawAssets(ctx, releaseID)
	if err != nil {
		return AssetInfo{}, true, err
	}
	var match *ghAsset
	uploadedCount := 0
	for i := range rawAssets {
		if rawAssets[i].State == "uploaded" {
			uploadedCount++
		}
		if rawAssets[i].Name == name {
			match = &rawAssets[i]
		}
	}
	if match == nil {
		if uploadedCount >= DefaultMaxAssetsPerVol {
			return AssetInfo{}, true, fmt.Errorf("%w: %s has %d assets", ErrVolumeFull, volumeTag, uploadedCount)
		}
		return AssetInfo{}, true, &StatusError{StatusCode: http.StatusUnprocessableEntity, Message: msg}
	}

	if match.State == "uploaded" {
		ai := match.toAssetInfo(volumeTag)
		s.cache.putAsset(ai)
		if isRetry && ai.Size == wantSize {
			// Idempotent recovery: our earlier attempt actually committed before disconnect.
			return ai, true, nil
		}
		return AssetInfo{}, true, &AlreadyExistsError{Existing: ai}
	}

	// Zombie "starter" asset: delete iff our own retry caused it OR it exceeded TTL.
	if isRetry || s.pacer.clock.Now().Sub(match.UpdatedAt) > s.starterZombieTTL {
		delURL := fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), match.ID)
		resp, body, err := s.doAPI(ctx, laneWrite, http.MethodDelete, delURL, nil, "application/vnd.github+json")
		if err != nil && !errors.Is(err, ErrNotFound) {
			return AssetInfo{}, true, err
		}
		if resp != nil && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
			return AssetInfo{}, true, mapHTTPStatus(resp.StatusCode, body)
		}
		s.zombiesCleaned.Add(1)
		return AssetInfo{}, false, nil
	}

	return AssetInfo{}, true, fmt.Errorf("%w: %s/%s has active starter asset", ErrUploadInProgress, volumeTag, name)
}

func (s *GitHubReleaseStore) Get(ctx context.Context, volumeTag, name string) (io.ReadCloser, AssetInfo, error) {
	info, err := s.Head(ctx, volumeTag, name)
	if err != nil {
		return nil, AssetInfo{}, err
	}
	rc, _, err := s.fetchAsset(ctx, volumeTag, name, false, 0, 0)
	if err != nil {
		return nil, AssetInfo{}, err
	}
	return rc, info, nil
}

func (s *GitHubReleaseStore) GetRange(ctx context.Context, volumeTag, name string, start, end int64) (io.ReadCloser, RangeInfo, error) {
	if err := validateRangeInputs(volumeTag, name, start, end); err != nil {
		return nil, RangeInfo{}, err
	}
	return s.fetchAsset(ctx, volumeTag, name, true, start, end)
}

// fetchAsset implements the decoupled two-phase download:
//   - Phase 1 (Control Plane): resolve signed CDN URL via api.github.com (no auto-redirect)
//   - Phase 2 (Data Plane): fetch bytes from signed CDN URL with ZERO auth headers
func (s *GitHubReleaseStore) fetchAsset(
	ctx context.Context,
	volumeTag, name string,
	useRange bool,
	start, end int64,
) (io.ReadCloser, RangeInfo, error) {
	cdnEvicted := false
	metaEvicted := false

	for {
		signedURL, fromCache := s.cache.getSignedURL(volumeTag, name)
		if fromCache {
			s.cacheHits.Add(1)
		} else {
			var err error
			var directResp *http.Response
			signedURL, directResp, err = s.resolveAssetURL(ctx, volumeTag, name, useRange, start, end)
			if err != nil {
				if errors.Is(err, ErrNotFound) && !metaEvicted {
					metaEvicted = true
					s.cache.evictVolume(volumeTag)
					continue
				}
				return nil, RangeInfo{}, err
			}
			// Fallback when a mock/proxy serves 200/206 directly without a 302 redirect.
			if directResp != nil {
				return s.validateDownloadResponse(directResp, nil, useRange, start, end)
			}
			s.cache.setSignedURL(volumeTag, name, signedURL)
		}

		// Phase 2: Data Plane request to signed CDN URL (zero Authorization header).
		dlCtx, cancel := context.WithCancel(ctx)
		req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, signedURL, nil)
		if err != nil {
			cancel()
			return nil, RangeInfo{}, err
		}
		if useRange {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		}
		s.cdnRequests.Add(1)
		resp, err := s.cdnClient.Do(req)
		if err != nil {
			cancel()
			return nil, RangeInfo{}, err
		}

		// If a cached signed URL expired/revoked early, evict and re-resolve once.
		if fromCache && !cdnEvicted && (resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusNotFound ||
			resp.StatusCode == http.StatusGone) {
			drainAndClose(resp.Body)
			cancel()
			cdnEvicted = true
			s.cache.evictSignedURL(volumeTag, name)
			continue
		}

		return s.validateDownloadResponse(resp, cancel, useRange, start, end)
	}
}

func (s *GitHubReleaseStore) resolveAssetURL(
	ctx context.Context,
	volumeTag, name string,
	useRange bool,
	start, end int64,
) (string, *http.Response, error) {
	info, err := s.Head(ctx, volumeTag, name)
	if err != nil {
		return "", nil, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), info.ID)

	reqCtx, cancel := context.WithTimeout(ctx, s.apiTimeout)
	defer cancel()

	isCanary, err := s.pacer.Acquire(reqCtx, laneRead)
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		if isCanary {
			s.pacer.ReleaseCanary()
		}
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token.Expose())
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if useRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	}

	s.apiCalls.Add(1)
	resp, err := s.apiClient.Do(req)
	if err != nil {
		s.pacer.OnError(isCanary)
		return "", nil, err
	}
	s.pacer.ObserveHeaders(resp.Header)

	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusMovedPermanently {
		loc := resp.Header.Get("Location")
		drainAndClose(resp.Body)
		s.pacer.OnSuccess(isCanary)
		if err := s.validateCDNURL(loc); err != nil {
			return "", nil, err
		}
		return loc, nil, nil
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		s.pacer.OnSuccess(isCanary)
		return "", resp, nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
	drainAndClose(resp.Body)
	msg := extractGHMessage(body)
	if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
		ra := parseRetryAfter(resp.Header, s.pacer.clock.Now())
		s.pacer.OnThrottle(isCanary, ra)
		return "", nil, &StatusError{StatusCode: resp.StatusCode, Message: msg, Err: ErrRateLimited}
	}
	s.pacer.OnSuccess(isCanary)
	return "", nil, mapHTTPStatus(resp.StatusCode, body)
}

func (s *GitHubReleaseStore) validateDownloadResponse(
	resp *http.Response,
	cancel context.CancelFunc,
	useRange bool,
	start, end int64,
) (io.ReadCloser, RangeInfo, error) {
	cleanup := func() {
		drainAndClose(resp.Body)
		if cancel != nil {
			cancel()
		}
	}

	if !useRange {
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
			cleanup()
			return nil, RangeInfo{}, mapHTTPStatus(resp.StatusCode, body)
		}
		rc := newIdleTimeoutReader(resp.Body, cancel, s.idleTimeout, &s.bytesDownloaded)
		return rc, RangeInfo{TotalSize: resp.ContentLength}, nil
	}

	// Strict Range alignment verification.
	switch resp.StatusCode {
	case http.StatusRequestedRangeNotSatisfiable:
		cleanup()
		return nil, RangeInfo{}, fmt.Errorf("%w: [%d, %d]", ErrRangeNotSatisfiable, start, end)

	case http.StatusPartialContent:
		rs, re, total, err := parseContentRange(resp.Header.Get("Content-Range"))
		if err != nil {
			cleanup()
			return nil, RangeInfo{}, fmt.Errorf("%w: %v", ErrRangeNotSupported, err)
		}
		if rs != start || re > end || re < rs {
			cleanup()
			return nil, RangeInfo{}, fmt.Errorf("%w: got Content-Range %d-%d for requested %d-%d", ErrRangeNotSupported, rs, re, start, end)
		}
		rc := newIdleTimeoutReader(resp.Body, cancel, s.idleTimeout, &s.bytesDownloaded)
		return rc, RangeInfo{
			Start:     rs,
			End:       re,
			Length:    re - rs + 1,
			TotalSize: total,
		}, nil

	case http.StatusOK:
		// Never accept 200 OK for start > 0 or when body exceeds requested window.
		wantMax := end - start + 1
		if start > 0 || resp.ContentLength < 0 || resp.ContentLength > wantMax {
			cleanup()
			return nil, RangeInfo{}, fmt.Errorf("%w: server returned 200 OK (Content-Length=%d) for Range bytes=%d-%d", ErrRangeNotSupported, resp.ContentLength, start, end)
		}
		ri := RangeInfo{
			Start:     0,
			End:       resp.ContentLength - 1,
			Length:    resp.ContentLength,
			TotalSize: resp.ContentLength,
		}
		if resp.ContentLength == 0 {
			ri.End = 0
		}
		rc := newIdleTimeoutReader(resp.Body, cancel, s.idleTimeout, &s.bytesDownloaded)
		return rc, ri, nil

	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		cleanup()
		return nil, RangeInfo{}, mapHTTPStatus(resp.StatusCode, body)
	}
}

func (s *GitHubReleaseStore) Delete(ctx context.Context, volumeTag, name string) error {
	info, err := s.Head(ctx, volumeTag, name)
	if err != nil {
		return err
	}
	delURL := fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), info.ID)
	resp, body, err := s.doAPI(ctx, laneWrite, http.MethodDelete, delURL, nil, "application/vnd.github+json")
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		s.cache.deleteAsset(volumeTag, name)
		return fmt.Errorf("%w: %s/%s", ErrNotFound, volumeTag, name)
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return mapHTTPStatus(resp.StatusCode, body)
	}
	s.cache.deleteAsset(volumeTag, name)
	return nil
}

func (s *GitHubReleaseStore) Stats() Stats {
	return Stats{
		APICalls:        s.apiCalls.Load(),
		CDNRequests:     s.cdnRequests.Load(),
		BytesUploaded:   s.bytesUploaded.Load(),
		BytesDownloaded: s.bytesDownloaded.Load(),
		Retries:         s.retries.Load(),
		RateLimitWaits:  s.pacer.rateLimitWaits.Load(),
		CacheHits:       s.cacheHits.Load(),
		CacheMisses:     s.cacheMisses.Load(),
		ZombiesCleaned:  s.zombiesCleaned.Load(),
	}
}

func (s *GitHubReleaseStore) Close() error {
	s.apiClient.CloseIdleConnections()
	s.cdnClient.CloseIdleConnections()
	return nil
}

func (s *GitHubReleaseStore) getReleaseByTag(ctx context.Context, tag string) (VolumeInfo, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), url.PathEscape(tag))
	resp, body, err := s.doAPI(ctx, laneRead, http.MethodGet, endpoint, nil, "application/vnd.github+json")
	if err != nil {
		return VolumeInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return VolumeInfo{}, mapHTTPStatus(resp.StatusCode, body)
	}
	var rel ghRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return VolumeInfo{}, fmt.Errorf("decode release %q: %w", tag, err)
	}
	return rel.toVolumeInfo(), nil
}

func (s *GitHubReleaseStore) createRelease(ctx context.Context, tag string) (VolumeInfo, error) {
	payload, _ := json.Marshal(map[string]any{
		"tag_name":   tag,
		"name":       tag,
		"draft":      false,
		"prerelease": false,
	})
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo))
	resp, body, err := s.doAPI(ctx, laneWrite, http.MethodPost, endpoint, payload, "application/vnd.github+json")
	if err != nil {
		return VolumeInfo{}, err
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		return VolumeInfo{}, fmt.Errorf("%w: release %s", ErrAlreadyExists, tag)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return VolumeInfo{}, mapHTTPStatus(resp.StatusCode, body)
	}
	var rel ghRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return VolumeInfo{}, fmt.Errorf("decode created release %q: %w", tag, err)
	}
	return rel.toVolumeInfo(), nil
}

func (s *GitHubReleaseStore) listRawAssets(ctx context.Context, releaseID int64) ([]ghAsset, error) {
	nextURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d/assets?per_page=100", s.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), releaseID)
	seenID := make(map[int64]struct{})
	var out []ghAsset

	for page := 0; nextURL != "" && page < maxAssetPages; page++ {
		if err := s.validateSameAPIOrigin(nextURL); err != nil {
			return nil, err
		}
		resp, body, err := s.doAPI(ctx, laneRead, http.MethodGet, nextURL, nil, "application/vnd.github+json")
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, mapHTTPStatus(resp.StatusCode, body)
		}
		var assets []ghAsset
		if err := json.Unmarshal(body, &assets); err != nil {
			return nil, fmt.Errorf("decode assets: %w", err)
		}
		for _, a := range assets {
			if _, dup := seenID[a.ID]; dup {
				continue
			}
			seenID[a.ID] = struct{}{}
			out = append(out, a)
		}
		nextURL = parseNextLink(resp.Header.Get("Link"))
		if nextURL != "" && page == maxAssetPages-1 {
			return nil, fmt.Errorf("assets pagination exceeded max page cap (%d)", maxAssetPages)
		}
	}
	return out, nil
}

func (s *GitHubReleaseStore) doAPI(
	ctx context.Context,
	l lane,
	method, endpoint string,
	payload []byte,
	accept string,
) (*http.Response, []byte, error) {
	return s.doAPIWithHeaders(ctx, l, method, endpoint, payload, accept, nil)
}

func (s *GitHubReleaseStore) doAPIWithHeaders(
	ctx context.Context,
	l lane,
	method, endpoint string,
	payload []byte,
	accept string,
	extraHeaders map[string]string,
) (*http.Response, []byte, error) {
	var lastErr error
	for attempt := 0; attempt <= s.maxRetries; attempt++ {
		if attempt > 0 {
			s.retries.Add(1)
		}
		reqCtx, cancel := context.WithTimeout(ctx, s.apiTimeout)
		isCanary, err := s.pacer.Acquire(reqCtx, l)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, endpoint, bodyReader)
		if err != nil {
			if isCanary {
				s.pacer.ReleaseCanary()
			}
			cancel()
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+s.token.Expose())
		req.Header.Set("Accept", accept)
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		for hk, hv := range extraHeaders {
			req.Header.Set(hk, hv)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		s.apiCalls.Add(1)
		resp, err := s.apiClient.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			wait := s.pacer.OnError(isCanary)
			if attempt == s.maxRetries || ctx.Err() != nil {
				return nil, nil, err
			}
			if serr := s.pacer.clock.Sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}

		s.pacer.ObserveHeaders(resp.Header)
		var (
			body    []byte
			readErr error
		)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			body, readErr = io.ReadAll(io.LimitReader(resp.Body, MaxAPIBodyBytes+1))
			if readErr == nil && int64(len(body)) > MaxAPIBodyBytes {
				readErr = fmt.Errorf("API response body exceeded %d byte limit", MaxAPIBodyBytes)
			}
		} else {
			body, _ = io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		}
		drainAndClose(resp.Body)
		cancel()
		if readErr != nil {
			lastErr = readErr
			wait := s.pacer.OnError(isCanary)
			if attempt == s.maxRetries || ctx.Err() != nil {
				return nil, nil, readErr
			}
			if serr := s.pacer.clock.Sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}

		msg := extractGHMessage(body)
		if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
			ra := parseRetryAfter(resp.Header, s.pacer.clock.Now())
			s.pacer.OnThrottle(isCanary, ra)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg, Err: ErrRateLimited}
			if attempt == s.maxRetries {
				return nil, nil, lastErr
			}
			continue
		}
		if resp.StatusCode >= 500 && resp.StatusCode < 600 {
			wait := s.pacer.OnError(isCanary)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg}
			if attempt == s.maxRetries {
				return nil, nil, lastErr
			}
			if serr := s.pacer.clock.Sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}

		s.pacer.OnSuccess(isCanary)
		return resp, body, nil
	}
	return nil, nil, lastErr
}

func (s *GitHubReleaseStore) validateSameAPIOrigin(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%w: invalid pagination URL %q", ErrInvalidInput, rawURL)
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	if origin != s.apiOrigin {
		return fmt.Errorf("%w: refusing cross-origin pagination URL %q (expected %s)", ErrUnauthorized, rawURL, s.apiOrigin)
	}
	return nil
}

func (s *GitHubReleaseStore) validateCDNURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%w: invalid CDN redirect URL %q", ErrInvalidInput, rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if scheme == "http" && (s.allowInsecureCDN || host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return nil
	}
	return fmt.Errorf("%w: insecure CDN redirect URL %q", ErrUnauthorized, rawURL)
}

func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, drainErrorLimitByte))
	_ = rc.Close()
}

func parseNextLink(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		if start := strings.IndexByte(part, '<'); start != -1 {
			if end := strings.IndexByte(part[start+1:], '>'); end != -1 {
				return part[start+1 : start+1+end]
			}
		}
	}
	return ""
}

func parseContentRange(header string) (start, end, total int64, err error) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes ") {
		return 0, 0, -1, fmt.Errorf("missing 'bytes ' prefix in Content-Range %q", header)
	}
	spec := strings.TrimPrefix(header, "bytes ")
	rangePart, totalPart, ok := strings.Cut(spec, "/")
	if !ok {
		return 0, 0, -1, fmt.Errorf("malformed Content-Range %q", header)
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, 0, -1, fmt.Errorf("malformed Content-Range span %q", header)
	}
	start, err = strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		return 0, 0, -1, fmt.Errorf("bad Content-Range start %q", header)
	}
	end, err = strconv.ParseInt(endStr, 10, 64)
	if err != nil {
		return 0, 0, -1, fmt.Errorf("bad Content-Range end %q", header)
	}
	if totalPart == "*" {
		total = -1
	} else {
		total, err = strconv.ParseInt(totalPart, 10, 64)
		if err != nil {
			return 0, 0, -1, fmt.Errorf("bad Content-Range total %q", header)
		}
	}
	return start, end, total, nil
}

func extractGHMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &e); err == nil && e.Message != "" {
		return e.Message
	}
	return strings.TrimSpace(string(body))
}

func mapHTTPStatus(statusCode int, body []byte) error {
	msg := extractGHMessage(body)
	switch statusCode {
	case http.StatusNotFound:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrNotFound}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrUnauthorized}
	case http.StatusRequestedRangeNotSatisfiable:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrRangeNotSatisfiable}
	case http.StatusTooManyRequests:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrRateLimited}
	default:
		return &StatusError{StatusCode: statusCode, Message: msg}
	}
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
