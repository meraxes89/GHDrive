package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
)

type mockAsset struct {
	ID        int64
	ReleaseID int64
	Name      string
	State     string
	Data      []byte
	UpdatedAt time.Time
}

type mockRelease struct {
	ID        int64
	Tag       string
	CreatedAt time.Time
}

type mockGitHub struct {
	mu             sync.Mutex
	nextRelID      int64
	nextAssetID    int64
	releases       map[string]*mockRelease
	assets         map[int64]*mockAsset
	tagRefs        map[string]bool
	apiSrv         *httptest.Server
	cdnSrv         *httptest.Server
	cdnAuthSeen    atomic.Bool
	cdnIgnoreRng   atomic.Bool
	cdnForce403    atomic.Bool
	nextDropPut    atomic.Bool
	nextCommitDrop atomic.Bool
	linkEvil       atomic.Bool
	linkLoop       atomic.Bool
	apiHits        atomic.Int64
}

func newMockGitHub(t *testing.T) *mockGitHub {
	t.Helper()
	m := &mockGitHub{
		nextRelID:   1,
		nextAssetID: 100,
		releases:    make(map[string]*mockRelease),
		assets:      make(map[int64]*mockAsset),
		tagRefs:     make(map[string]bool),
	}

	m.cdnSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			m.cdnAuthSeen.Store(true)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if m.cdnForce403.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		idStr := strings.TrimPrefix(r.URL.Path, "/cdn/")
		id, _ := strconv.ParseInt(idStr, 10, 64)

		m.mu.Lock()
		a, ok := m.assets[id]
		var data []byte
		if ok {
			data = append([]byte{}, a.Data...)
		}
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		rng := r.Header.Get("Range")
		if rng == "" || m.cdnIgnoreRng.Load() {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, _ := strconv.ParseInt(parts[0], 10, 64)
		end, _ := strconv.ParseInt(parts[1], 10, 64)
		if start >= int64(len(data)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= int64(len(data)) {
			end = int64(len(data)) - 1
		}
		chunk := data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
	}))
	t.Cleanup(m.cdnSrv.Close)

	m.apiSrv = httptest.NewServer(http.HandlerFunc(m.handleAPI))
	t.Cleanup(m.apiSrv.Close)
	return m
}

func (m *mockGitHub) newStore(t *testing.T, opts GitHubOptions) *GitHubReleaseStore {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = newFakeClock(time.Now().UTC())
	}
	cfg := config.Config{
		Repo:             "owner/repo",
		Owner:            "owner",
		RepoName:         "repo",
		Token:            config.NewSecret("ghp_test_secret_token"),
		Transfers:        4,
		GitHubAPIBase:    m.apiSrv.URL,
		GitHubUploadBase: m.apiSrv.URL,
	}
	s, err := NewGitHubReleaseStore(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func (m *mockGitHub) handleAPI(w http.ResponseWriter, r *http.Request) {
	m.apiHits.Add(1)
	if r.Header.Get("Authorization") != "Bearer ghp_test_secret_token" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		return
	}
	path := r.URL.Path

	// GET /repos/owner/repo
	if path == "/repos/owner/repo" && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"archived":false,"permissions":{"push":true}}`))
		return
	}

	// DELETE /repos/owner/repo/git/refs/tags/{tag}
	if strings.HasPrefix(path, "/repos/owner/repo/git/refs/tags/") && r.Method == http.MethodDelete {
		tag := strings.TrimPrefix(path, "/repos/owner/repo/git/refs/tags/")
		m.mu.Lock()
		delete(m.tagRefs, tag)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// GET /repos/owner/repo/releases
	if path == "/repos/owner/repo/releases" && r.Method == http.MethodGet {
		if m.linkEvil.Load() {
			w.Header().Set("Link", `<https://evil.example/page2>; rel="next"`)
		} else if m.linkLoop.Load() {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/owner/repo/releases?per_page=100>; rel="next"`, m.apiSrv.URL))
		}
		m.mu.Lock()
		var list []ghRelease
		for _, rel := range m.releases {
			list = append(list, ghRelease{ID: rel.ID, TagName: rel.Tag, CreatedAt: rel.CreatedAt})
		}
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(list)
		return
	}

	// POST /repos/owner/repo/releases
	if path == "/repos/owner/repo/releases" && r.Method == http.MethodPost {
		var req struct {
			TagName string `json:"tag_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		if _, exists := m.releases[req.TagName]; exists {
			m.mu.Unlock()
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"code":"already_exists"}]}`))
			return
		}
		rel := &mockRelease{ID: m.nextRelID, Tag: req.TagName, CreatedAt: time.Now().UTC()}
		m.nextRelID++
		m.releases[req.TagName] = rel
		m.tagRefs[req.TagName] = true
		m.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ghRelease{ID: rel.ID, TagName: rel.Tag, CreatedAt: rel.CreatedAt})
		return
	}

	// GET /repos/owner/repo/releases/tags/{tag}
	if strings.HasPrefix(path, "/repos/owner/repo/releases/tags/") && r.Method == http.MethodGet {
		tag := strings.TrimPrefix(path, "/repos/owner/repo/releases/tags/")
		m.mu.Lock()
		rel, ok := m.releases[tag]
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(ghRelease{ID: rel.ID, TagName: rel.Tag, CreatedAt: rel.CreatedAt})
		return
	}

	// DELETE /repos/owner/repo/releases/{id}
	if strings.HasPrefix(path, "/repos/owner/repo/releases/") && !strings.Contains(strings.TrimPrefix(path, "/repos/owner/repo/releases/"), "/") && r.Method == http.MethodDelete {
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/repos/owner/repo/releases/"), 10, 64)
		m.mu.Lock()
		found := false
		for tag, rel := range m.releases {
			if rel.ID == id {
				delete(m.releases, tag)
				found = true
				break
			}
		}
		m.mu.Unlock()
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// /repos/owner/repo/releases/{id}/assets (GET list / POST upload)
	if strings.HasPrefix(path, "/repos/owner/repo/releases/") && strings.HasSuffix(path, "/assets") {
		mid := strings.TrimSuffix(strings.TrimPrefix(path, "/repos/owner/repo/releases/"), "/assets")
		relID, _ := strconv.ParseInt(mid, 10, 64)

		if r.Method == http.MethodGet {
			m.mu.Lock()
			list := make([]ghAsset, 0)
			for _, a := range m.assets {
				if a.ReleaseID == relID {
					list = append(list, ghAsset{ID: a.ID, Name: a.Name, Size: int64(len(a.Data)), State: a.State, UpdatedAt: a.UpdatedAt})
				}
			}
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(list)
			return
		}

		if r.Method == http.MethodPost {
			name := r.URL.Query().Get("name")
			data, _ := io.ReadAll(r.Body)

			m.mu.Lock()
			for _, existing := range m.assets {
				if existing.ReleaseID == relID && existing.Name == name {
					m.mu.Unlock()
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"code":"already_exists"}]}`))
					return
				}
			}

			if m.nextDropPut.CompareAndSwap(true, false) {
				// Leave a zombie "starter" asset and fail with 502.
				id := m.nextAssetID
				m.nextAssetID++
				m.assets[id] = &mockAsset{ID: id, ReleaseID: relID, Name: name, State: "starter", UpdatedAt: time.Now().UTC()}
				m.mu.Unlock()
				w.WriteHeader(http.StatusBadGateway)
				return
			}

			id := m.nextAssetID
			m.nextAssetID++
			a := &mockAsset{ID: id, ReleaseID: relID, Name: name, State: "uploaded", Data: data, UpdatedAt: time.Now().UTC()}
			m.assets[id] = a
			m.mu.Unlock()

			if m.nextCommitDrop.CompareAndSwap(true, false) {
				// Committed server-side, but client sees 502 ambiguous error.
				w.WriteHeader(http.StatusBadGateway)
				return
			}

			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(ghAsset{ID: a.ID, Name: a.Name, Size: int64(len(a.Data)), State: a.State, UpdatedAt: a.UpdatedAt})
			return
		}
	}

	// /repos/owner/repo/releases/assets/{id} (GET 302 / DELETE)
	if strings.HasPrefix(path, "/repos/owner/repo/releases/assets/") {
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/repos/owner/repo/releases/assets/"), 10, 64)
		if r.Method == http.MethodDelete {
			m.mu.Lock()
			_, ok := m.assets[id]
			delete(m.assets, id)
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet {
			m.mu.Lock()
			_, ok := m.assets[id]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			exp := time.Now().Add(40 * time.Second).Format(time.RFC3339)
			w.Header().Set("Location", fmt.Sprintf("%s/cdn/%d?se=%s", m.cdnSrv.URL, id, exp))
			w.WriteHeader(http.StatusFound)
			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

func TestGitHubReleaseStoreConformance(t *testing.T) {
	RunConformanceSuite(t, func(t *testing.T) BlobStore {
		m := newMockGitHub(t)
		return m.newStore(t, GitHubOptions{})
	})
}

func TestGitHub_ZombieStarterRecoveryAndFreshProtection(t *testing.T) {
	m := newMockGitHub(t)
	s := m.newStore(t, GitHubOptions{StarterZombieTTL: 15 * time.Minute})
	ctx := context.Background()

	vol, err := s.EnsureVolume(ctx, "vol-z")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Drop first Put leaving a zombie "starter" asset -> retry self-heals!
	m.nextDropPut.Store(true)
	payload := []byte("zombie-recovery-payload")
	ai, err := s.Put(ctx, "vol-z", "c_rec.enc", bytes.NewReader(payload), PutOptions{Size: int64(len(payload))})
	if err != nil {
		t.Fatalf("Put should self-heal own zombie starter, got: %v", err)
	}
	if ai.Size != int64(len(payload)) || s.Stats().ZombiesCleaned != 1 {
		t.Fatalf("unexpected stats/info: ai=%+v stats=%+v", ai, s.Stats())
	}

	// 2. Fresh foreign starter asset must be hidden from List/Head and return ErrUploadInProgress.
	m.mu.Lock()
	m.assets[999] = &mockAsset{ID: 999, ReleaseID: vol.ID, Name: "foreign.enc", State: "starter", UpdatedAt: time.Now().UTC()}
	m.mu.Unlock()

	s.cache.evictVolume("vol-z")
	if _, err := s.Head(ctx, "vol-z", "foreign.enc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("starter asset must not be visible in Head, got %v", err)
	}
	if _, err := s.Put(ctx, "vol-z", "foreign.enc", bytes.NewReader([]byte("x")), PutOptions{Size: 1}); !errors.Is(err, ErrUploadInProgress) {
		t.Fatalf("fresh foreign starter must return ErrUploadInProgress, got %v", err)
	}
}

func TestGitHub_IdempotentPostCommitDropRecovery(t *testing.T) {
	m := newMockGitHub(t)
	s := m.newStore(t, GitHubOptions{})
	ctx := context.Background()
	if _, err := s.EnsureVolume(ctx, "vol-idemp"); err != nil {
		t.Fatal(err)
	}

	m.nextCommitDrop.Store(true)
	payload := []byte("committed-before-502")
	ai, err := s.Put(ctx, "vol-idemp", "c_ok.enc", bytes.NewReader(payload), PutOptions{Size: int64(len(payload))})
	if err != nil {
		t.Fatalf("expected idempotent recovery after 502, got %v", err)
	}
	if ai.Size != int64(len(payload)) {
		t.Fatalf("recovered size = %d, want %d", ai.Size, len(payload))
	}
}

func TestGitHub_CDNAuthStripAndSignedURLCache(t *testing.T) {
	m := newMockGitHub(t)
	s := m.newStore(t, GitHubOptions{})
	ctx := context.Background()
	if _, err := s.EnsureVolume(ctx, "vol-cdn"); err != nil {
		t.Fatal(err)
	}
	payload := []byte("0123456789abcdef")
	if _, err := s.Put(ctx, "vol-cdn", "pack.enc", bytes.NewReader(payload), PutOptions{Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.List(ctx, "vol-cdn"); err != nil {
		t.Fatal(err)
	}
	beforeAPI := s.Stats().APICalls
	// First GetRange resolves 302 once and fetches from CDN.
	rc1, _, err := s.GetRange(ctx, "vol-cdn", "pack.enc", 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(rc1)
	_ = rc1.Close()
	afterFirst := s.Stats().APICalls
	if afterFirst != beforeAPI+1 {
		t.Fatalf("expected 1 API call for first GetRange, got %d", afterFirst-beforeAPI)
	}

	// Second GetRange MUST reuse cached signed URL (0 new API calls!).
	rc2, _, err := s.GetRange(ctx, "vol-cdn", "pack.enc", 4, 7)
	if err != nil {
		t.Fatal(err)
	}
	got2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(got2) != "4567" || s.Stats().APICalls != afterFirst {
		t.Fatalf("expected signed URL cache hit: got=%q apiCalls=%d want=%d", got2, s.Stats().APICalls, afterFirst)
	}

	// Simulate early CDN 403 -> evict and re-resolve once transparently.
	m.cdnForce403.Store(true)
	rc3, _, err := s.GetRange(ctx, "vol-cdn", "pack.enc", 8, 11)
	if err != nil {
		t.Fatalf("expected transparent re-resolve after CDN 403, got %v", err)
	}
	got3, _ := io.ReadAll(rc3)
	_ = rc3.Close()
	if string(got3) != "89ab" {
		t.Fatalf("got3 = %q, want 89ab", got3)
	}

	if m.cdnAuthSeen.Load() {
		t.Fatal("SECURITY VIOLATION: Authorization header leaked to CDN!")
	}
}

func TestGitHub_GetRangeRejects200OKForNonZeroStart(t *testing.T) {
	m := newMockGitHub(t)
	m.cdnIgnoreRng.Store(true)
	s := m.newStore(t, GitHubOptions{})
	ctx := context.Background()
	if _, err := s.EnsureVolume(ctx, "vol-bad200"); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("X"), 1024)
	if _, err := s.Put(ctx, "vol-bad200", "pack.enc", bytes.NewReader(payload), PutOptions{Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.GetRange(ctx, "vol-bad200", "pack.enc", 100, 200); !errors.Is(err, ErrRangeNotSupported) {
		t.Fatalf("expected ErrRangeNotSupported when server returns 200 OK for start>0, got %v", err)
	}
}

func TestGitHub_LinkSSRFAndLoopRejected(t *testing.T) {
	m := newMockGitHub(t)
	s := m.newStore(t, GitHubOptions{})
	ctx := context.Background()

	m.linkEvil.Store(true)
	if _, err := s.ListVolumes(ctx, ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("cross-origin Link expected ErrUnauthorized, got %v", err)
	}

	m.linkEvil.Store(false)
	m.linkLoop.Store(true)
	if _, err := s.ListVolumes(ctx, ""); err == nil || !strings.Contains(err.Error(), "max page cap") {
		t.Fatalf("self-referential Link loop expected max page cap error, got %v", err)
	}
}
