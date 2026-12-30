package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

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
		vol, err := getReleaseByTag(ctx, s.tr, s.owner, s.repo, volumeTag)
		if err != nil {
			return nil, err
		}
		s.cache.setVolume(vol)

		rawAssets, err := listRawAssets(ctx, s.tr, s.owner, s.repo, vol.ID)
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

func listRawAssets(ctx context.Context, tr *ghTransport, owner, repo string, releaseID int64) ([]ghAsset, error) {
	nextURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d/assets?per_page=100", tr.apiBase, url.PathEscape(owner), url.PathEscape(repo), releaseID)
	seenID := make(map[int64]struct{})
	var out []ghAsset

	for page := 0; nextURL != "" && page < maxAssetPages; page++ {
		if err := tr.validateSameAPIOrigin(nextURL); err != nil {
			return nil, err
		}
		resp, body, err := tr.doAPI(ctx, laneRead, http.MethodGet, nextURL, nil, "application/vnd.github+json")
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
		s.tr.cdnRequests.Add(1)
		resp, err := s.tr.cdnClient.Do(req)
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
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), info.ID)

	reqCtx, cancel := context.WithTimeout(ctx, s.tr.apiTimeout)
	defer cancel()

	isCanary, err := s.tr.pacer.Acquire(reqCtx, laneRead)
	if err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		if isCanary {
			s.tr.pacer.ReleaseCanary()
		}
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.tr.token.Expose())
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if useRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	}

	s.tr.apiCalls.Add(1)
	resp, err := s.tr.apiClient.Do(req)
	if err != nil {
		s.tr.pacer.OnError(isCanary)
		return "", nil, err
	}
	s.tr.pacer.ObserveHeaders(resp.Header)

	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusMovedPermanently {
		loc := resp.Header.Get("Location")
		drainAndClose(resp.Body)
		s.tr.pacer.OnSuccess(isCanary)
		if err := s.tr.validateCDNURL(loc); err != nil {
			return "", nil, err
		}
		return loc, nil, nil
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		s.tr.pacer.OnSuccess(isCanary)
		return "", resp, nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
	drainAndClose(resp.Body)
	msg := extractGHMessage(body)
	if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
		ra := parseRetryAfter(resp.Header, s.tr.pacer.clock.Now())
		s.tr.pacer.OnThrottle(isCanary, ra)
		return "", nil, &StatusError{StatusCode: resp.StatusCode, Message: msg, Err: ErrRateLimited}
	}
	s.tr.pacer.OnSuccess(isCanary)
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
		rc := newIdleTimeoutReader(resp.Body, cancel, s.tr.idleTimeout, &s.bytesDownloaded)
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
		rc := newIdleTimeoutReader(resp.Body, cancel, s.tr.idleTimeout, &s.bytesDownloaded)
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
		rc := newIdleTimeoutReader(resp.Body, cancel, s.tr.idleTimeout, &s.bytesDownloaded)
		return rc, ri, nil

	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		cleanup()
		return nil, RangeInfo{}, mapHTTPStatus(resp.StatusCode, body)
	}
}
