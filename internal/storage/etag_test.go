package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/meraxes89/GHDrive/internal/config"
)

func TestUploadClientUsesMultiTCPAndAPIClientUsesH2(t *testing.T) {
	cfg := config.Config{
		Owner:            "alice",
		RepoName:         "vault",
		Token:            config.NewSecret("ghp_test"),
		GitHubAPIBase:    "https://api.github.com",
		GitHubUploadBase: "https://uploads.github.com",
		Transfers:        4,
	}
	s, err := NewGitHubReleaseStore(cfg, GitHubOptions{})
	if err != nil {
		t.Fatalf("NewGitHubReleaseStore: %v", err)
	}
	apiTr := s.tr.apiClient.Transport.(*http.Transport)
	upTr := s.tr.uploadClient.Transport.(*http.Transport)
	cdnTr := s.tr.cdnClient.Transport.(*http.Transport)

	if !apiTr.ForceAttemptHTTP2 {
		t.Fatalf("expected apiClient to keep HTTP/2 enabled")
	}
	if upTr.ForceAttemptHTTP2 || upTr.TLSNextProto == nil {
		t.Fatalf("expected uploadClient to disable HTTP/2 for multi-TCP uploads")
	}
	if upTr.WriteBufferSize != bulkSocketBufBytes || cdnTr.ReadBufferSize != bulkSocketBufBytes {
		t.Fatalf("expected tuned %d byte socket buffers, got up=%d cdn=%d",
			bulkSocketBufBytes, upTr.WriteBufferSize, cdnTr.ReadBufferSize)
	}
}

func TestListVolumesETagConditionalCache(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"rel-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"rel-v1"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1,"tag_name":"vol-0001","upload_url":"https://uploads.github.com/repos/alice/vault/releases/1/assets{?name,label}","assets":[]}]`))
	}))
	defer srv.Close()

	cfg := config.Config{
		Owner:             "alice",
		RepoName:          "vault",
		Token:             config.NewSecret("ghp_test"),
		GitHubAPIBase:     srv.URL,
		GitHubUploadBase:  srv.URL,
		AllowInsecureHTTP: true,
		Transfers:         2,
	}
	s, err := NewGitHubReleaseStore(cfg, GitHubOptions{AllowInsecureCDN: true})
	if err != nil {
		t.Fatalf("NewGitHubReleaseStore: %v", err)
	}

	v1, err := s.ListVolumes(context.Background(), "")
	if err != nil || len(v1) != 1 || v1[0].Tag != "vol-0001" {
		t.Fatalf("first ListVolumes failed: v=%+v err=%v", v1, err)
	}
	v2, err := s.ListVolumes(context.Background(), "")
	if err != nil || len(v2) != 1 || v2[0].Tag != "vol-0001" {
		t.Fatalf("second ListVolumes failed: v=%+v err=%v", v2, err)
	}
	if s.tr.etagHits.Load() != 1 || hits.Load() != 2 {
		t.Fatalf("expected 1 ETag 304 hit across 2 calls, got etagHits=%d serverHits=%d", s.tr.etagHits.Load(), hits.Load())
	}
}
