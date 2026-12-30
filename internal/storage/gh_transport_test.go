package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
)

func TestGHTransport_RedirectBlockedAndClose(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization leaked to redirect target!")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer api.Close()

	u, err := url.Parse(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Transfers:         2,
		Token:             config.NewSecret("ghp_test_token"),
		AllowInsecureHTTP: true,
	}
	tr := newGHTransport(cfg, api.URL, api.URL, u, GitHubOptions{MaxRetries: 1, APITimeout: 5 * time.Second}, realClock{})
	defer tr.close()

	resp, _, err := tr.doAPI(context.Background(), laneRead, http.MethodGet, api.URL+"/test", nil, "application/vnd.github+json")
	if err != nil {
		t.Fatalf("doAPI: %v", err)
	}
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 (no auto-follow), got %d", resp.StatusCode)
	}
	if !strings.EqualFold(tr.apiOrigin, strings.ToLower(u.Scheme)+"://"+strings.ToLower(u.Host)) {
		t.Fatalf("unexpected apiOrigin %q", tr.apiOrigin)
	}
}
