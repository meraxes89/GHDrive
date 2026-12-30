package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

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

	for attempt := 0; attempt <= s.tr.maxRetries; attempt++ {
		if attempt > 0 {
			s.tr.retries.Add(1)
			if _, err := body.Seek(origin, io.SeekStart); err != nil {
				return AssetInfo{}, err
			}
		}

		isCanary, err := s.tr.pacer.Acquire(ctx, laneWrite)
		if err != nil {
			return AssetInfo{}, err
		}

		uploadURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d/assets?name=%s",
			s.tr.uploadBase, url.PathEscape(s.owner), url.PathEscape(s.repo), releaseID, url.QueryEscape(name))

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, io.LimitReader(body, opts.Size))
		if err != nil {
			if isCanary {
				s.tr.pacer.ReleaseCanary()
			}
			return AssetInfo{}, err
		}
		req.ContentLength = opts.Size
		req.Header.Set("Authorization", "Bearer "+s.tr.token.Expose())
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		req.Header.Set("Content-Type", contentType)

		s.tr.apiCalls.Add(1)
		resp, err := s.tr.uploadClient.Do(req)
		if err != nil {
			lastErr = err
			wait := s.tr.pacer.OnError(isCanary)
			if attempt == s.tr.maxRetries || ctx.Err() != nil {
				return AssetInfo{}, err
			}
			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, wait, err)
			}
			if serr := s.tr.pacer.clock.Sleep(ctx, wait); serr != nil {
				return AssetInfo{}, serr
			}
			continue
		}

		s.tr.pacer.ObserveHeaders(resp.Header)
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		drainAndClose(resp.Body)

		if resp.StatusCode == http.StatusCreated {
			s.tr.pacer.OnSuccess(isCanary)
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
			s.tr.pacer.OnSuccess(isCanary)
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
			s.tr.pacer.OnSuccess(isCanary)
			ai, resolved, rerr := s.resolveUploadCollision(ctx, volumeTag, releaseID, name, opts.Size, attempt > 0, respBody)
			if resolved {
				if rerr != nil {
					return AssetInfo{}, rerr
				}
				return ai, nil
			}
			// Zombie deleted — retry immediately (within retry budget).
			lastErr = ErrUploadInProgress
			if attempt == s.tr.maxRetries {
				return AssetInfo{}, ErrUploadInProgress
			}
			continue
		}

		msg := extractGHMessage(respBody)
		if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
			ra := parseRetryAfter(resp.Header, s.tr.pacer.clock.Now())
			wait := s.tr.pacer.OnThrottle(isCanary, ra)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg, Err: ErrRateLimited}
			if attempt == s.tr.maxRetries {
				return AssetInfo{}, lastErr
			}
			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, wait, lastErr)
			}
			continue
		}

		if resp.StatusCode >= 500 && resp.StatusCode < 600 {
			wait := s.tr.pacer.OnError(isCanary)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg}
			if attempt == s.tr.maxRetries {
				return AssetInfo{}, lastErr
			}
			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, wait, lastErr)
			}
			if serr := s.tr.pacer.clock.Sleep(ctx, wait); serr != nil {
				return AssetInfo{}, serr
			}
			continue
		}

		s.tr.pacer.OnSuccess(isCanary)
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

	rawAssets, err := listRawAssets(ctx, s.tr, s.owner, s.repo, releaseID)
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
	if isRetry || s.tr.pacer.clock.Now().Sub(match.UpdatedAt) > s.starterZombieTTL {
		delURL := fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), match.ID)
		resp, body, err := s.tr.doAPI(ctx, laneWrite, http.MethodDelete, delURL, nil, "application/vnd.github+json")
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

func (s *GitHubReleaseStore) Delete(ctx context.Context, volumeTag, name string) error {
	info, err := s.Head(ctx, volumeTag, name)
	if err != nil {
		return err
	}
	delURL := fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), info.ID)
	resp, body, err := s.tr.doAPI(ctx, laneWrite, http.MethodDelete, delURL, nil, "application/vnd.github+json")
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
