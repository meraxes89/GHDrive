package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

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
		v, err := getReleaseByTag(ctx, s.tr, s.owner, s.repo, volumeTag)
		if err == nil {
			s.cache.setVolume(v)
			return v, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return VolumeInfo{}, err
		}

		// Create release; handle concurrent 422 already_exists race.
		v, err = createRelease(ctx, s.tr, s.owner, s.repo, volumeTag)
		if err != nil {
			if errors.Is(err, ErrAlreadyExists) {
				v2, err2 := getReleaseByTag(ctx, s.tr, s.owner, s.repo, volumeTag)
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
	nextURL := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo))
	seenID := make(map[int64]struct{})
	var out []VolumeInfo

	for page := 0; nextURL != "" && page < maxReleasePages; page++ {
		if err := s.tr.validateSameAPIOrigin(nextURL); err != nil {
			return nil, err
		}
		var extra map[string]string
		cached, hasCached := s.tr.getETagPage(nextURL)
		if hasCached && cached.etag != "" {
			extra = map[string]string{"If-None-Match": cached.etag}
		}

		resp, body, err := s.tr.doAPIWithHeaders(ctx, laneRead, http.MethodGet, nextURL, nil, "application/vnd.github+json", extra)
		if err != nil {
			return nil, err
		}
		var releases []ghRelease
		var linkNext string
		if resp.StatusCode == http.StatusNotModified && hasCached {
			s.tr.etagHits.Add(1)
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
				s.tr.putETagPage(nextURL, etagPageEntry{
					etag:     etag,
					nextURL:  linkNext,
					releases: releases,
				})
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
	vol, err := getReleaseByTag(ctx, s.tr, s.owner, s.repo, volumeTag)
	if err != nil {
		return err
	}
	rawAssets, err := listRawAssets(ctx, s.tr, s.owner, s.repo, vol.ID)
	if err != nil {
		return err
	}
	for _, a := range rawAssets {
		if a.State == "uploaded" {
			return fmt.Errorf("%w: volume %s still contains %s", ErrVolumeNotEmpty, volumeTag, a.Name)
		}
	}

	delURL := fmt.Sprintf("%s/repos/%s/%s/releases/%d", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), vol.ID)
	resp, body, err := s.tr.doAPI(ctx, laneWrite, http.MethodDelete, delURL, nil, "application/vnd.github+json")
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return mapHTTPStatus(resp.StatusCode, body)
	}
	s.cache.evictVolume(volumeTag)

	// Best-effort cleanup of the orphaned Git tag ref.
	refURL := fmt.Sprintf("%s/repos/%s/%s/git/refs/tags/%s", s.tr.apiBase, url.PathEscape(s.owner), url.PathEscape(s.repo), url.PathEscape(volumeTag))
	_, _, _ = s.tr.doAPI(ctx, laneWrite, http.MethodDelete, refURL, nil, "application/vnd.github+json")
	return nil
}

func getReleaseByTag(ctx context.Context, tr *ghTransport, owner, repo, tag string) (VolumeInfo, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", tr.apiBase, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(tag))
	resp, body, err := tr.doAPI(ctx, laneRead, http.MethodGet, endpoint, nil, "application/vnd.github+json")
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

func createRelease(ctx context.Context, tr *ghTransport, owner, repo, tag string) (VolumeInfo, error) {
	payload, _ := json.Marshal(map[string]any{
		"tag_name":   tag,
		"name":       tag,
		"draft":      false,
		"prerelease": false,
	})
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases", tr.apiBase, url.PathEscape(owner), url.PathEscape(repo))
	resp, body, err := tr.doAPI(ctx, laneWrite, http.MethodPost, endpoint, payload, "application/vnd.github+json")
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
