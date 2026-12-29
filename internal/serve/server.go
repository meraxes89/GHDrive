package serve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
)

// Mode selects the served protocol.
type Mode uint8

const (
	ModeHTTP Mode = iota
	ModeWebDAV
)

// Config configures the read-only HTTP or WebDAV server.
type Config struct {
	Mode         Mode
	Addr         string        // Default "127.0.0.1:8080"
	Prefix       string        // Optional remote subtree prefix ("" = vault root)
	User         string        // Optional Basic Auth username
	Pass         config.Secret // Loaded via --pass-file / GHDRIVE_SERVE_PASS / hidden prompt
	AllowNoAuth  bool          // Required to bind non-loopback without auth
	AllowHosts   []string      // Extra allowed Host headers beyond loopback/Addr
	TLSCertFile  string        // Optional HTTPS cert
	TLSKeyFile   string        // Optional HTTPS key
	CacheMaxRAM  int64         // Default 64 MiB (FrameCache bound)
	SyncInterval time.Duration // Default 0 (disabled); optional background SyncPull
	Logger       *slog.Logger
}

// Server serves encrypted GHDrive vault entries over read-only HTTP or WebDAV.
type Server struct {
	cfg     Config
	eng     *engine.Engine
	idx     *manifest.Index
	mgr     *manifest.Manager
	cache   *engine.FrameCache
	prefix  string
	hosts   map[string]struct{}
	userSum [32]byte
	passSum [32]byte
	hasAuth bool
	logger  *slog.Logger
}

// IsLoopbackAddr reports whether addr binds strictly to a loopback host.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.TrimSpace(strings.ToLower(strings.Trim(host, "[]")))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NewServer validates security invariants and constructs a Server.
func NewServer(cfg Config, eng *engine.Engine, idx *manifest.Index, mgr *manifest.Manager) (*Server, error) {
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:8080"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	hasAuth := cfg.User != "" || !cfg.Pass.IsEmpty()
	if hasAuth && (cfg.User == "" || cfg.Pass.IsEmpty()) {
		return nil, errors.New("serve: both username and password are required when auth is enabled")
	}
	if !hasAuth && !IsLoopbackAddr(cfg.Addr) && !cfg.AllowNoAuth {
		return nil, fmt.Errorf("serve: refusing to bind non-loopback address %q without auth (configure --user + --pass-file / GHDRIVE_SERVE_PASS or pass --allow-no-auth)", cfg.Addr)
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return nil, errors.New("serve: both --tls-cert and --tls-key are required for TLS")
	}

	prefix := strings.Trim(strings.ReplaceAll(cfg.Prefix, "\\", "/"), "/")
	if prefix == "." {
		prefix = ""
	}
	if prefix != "" {
		if err := manifest.ValidateLogicalPath(prefix); err != nil {
			return nil, fmt.Errorf("serve: invalid prefix %q: %w", cfg.Prefix, err)
		}
	}

	hosts := buildHostAllowlist(cfg.Addr, cfg.AllowHosts)
	s := &Server{
		cfg:     cfg,
		eng:     eng,
		idx:     idx,
		mgr:     mgr,
		cache:   engine.NewFrameCache(cfg.CacheMaxRAM),
		prefix:  prefix,
		hosts:   hosts,
		hasAuth: hasAuth,
		logger:  cfg.Logger.With("component", "serve"),
	}
	if hasAuth {
		s.userSum = sha256.Sum256([]byte(cfg.User))
		s.passSum = sha256.Sum256([]byte(cfg.Pass.Expose()))
	}
	return s, nil
}

// Close zeroes decrypted frame cache memory.
func (s *Server) Close() {
	if s.cache != nil {
		s.cache.Close()
	}
}

// Handler returns the wrapped http.Handler with Host-allowlist and Basic Auth middleware.
func (s *Server) Handler() http.Handler {
	var core http.Handler
	if s.cfg.Mode == ModeWebDAV {
		core = http.HandlerFunc(s.serveWebDAV)
	} else {
		core = http.HandlerFunc(s.serveHTTP)
	}
	return s.securityMiddleware(core)
}

// ListenAndServe starts the HTTP(S) server and shuts down cleanly on ctx cancellation.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves on an existing net.Listener with graceful 10s shutdown and FrameCache zeroing.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer s.Close()

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		WriteTimeout:      0, // Never abort long-running video streams
	}

	if s.cfg.SyncInterval > 0 && s.mgr != nil {
		go func() {
			t := time.NewTicker(s.cfg.SyncInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if _, err := s.mgr.SyncPull(ctx); err != nil && ctx.Err() == nil {
						s.logger.Warn("background sync failed", "err", err)
					}
				}
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		var err error
		if s.cfg.TLSCertFile != "" {
			err = srv.ServeTLS(ln, s.cfg.TLSCertFile, s.cfg.TLSKeyFile)
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	}
}

func buildHostAllowlist(addr string, extra []string) map[string]struct{} {
	m := map[string]struct{}{
		"localhost": {},
		"127.0.0.1": {},
		"::1":       {},
	}
	if h, _, err := net.SplitHostPort(addr); err == nil {
		h = strings.ToLower(strings.Trim(h, "[]"))
		if h != "" && h != "0.0.0.0" && h != "::" {
			m[h] = struct{}{}
		}
	}
	for _, e := range extra {
		h := strings.ToLower(strings.TrimSpace(strings.Trim(e, "[]")))
		if hostOnly, _, err := net.SplitHostPort(h); err == nil {
			h = strings.Trim(hostOnly, "[]")
		}
		if h != "" {
			m[h] = struct{}{}
		}
	}
	return m
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS rebinding guard: validate Host header hostname.
		reqHost := r.Host
		if h, _, err := net.SplitHostPort(reqHost); err == nil {
			reqHost = h
		}
		reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))
		if _, ok := s.hosts[reqHost]; !ok {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}

		// Constant-time Basic Auth.
		if s.hasAuth {
			u, p, ok := r.BasicAuth()
			uSum := sha256.Sum256([]byte(u))
			pSum := sha256.Sum256([]byte(p))
			uMatch := subtle.ConstantTimeCompare(uSum[:], s.userSum[:]) == 1
			pMatch := subtle.ConstantTimeCompare(pSum[:], s.passSum[:]) == 1
			if !ok || !uMatch || !pMatch {
				w.Header().Set("WWW-Authenticate", `Basic realm="GHDrive"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

type dirItem struct {
	Name      string
	FullPath  string // logical path relative to server prefix
	IsDir     bool
	Size      int64
	ModTime   time.Time
	Entry     manifest.FileEntry
	HumanSize string
	Href      string
}

// resolveLogical maps a URL path to a safe logical vault path under s.prefix.
func (s *Server) resolveLogical(urlPath string) (rel, logical string, ok bool) {
	if strings.ContainsRune(urlPath, '\x00') || strings.Contains(urlPath, "\\") {
		return "", "", false
	}
	clean := strings.TrimPrefix(path.Clean("/"+urlPath), "/")
	if clean == "." {
		clean = ""
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return "", "", false
	}
	if s.prefix == "" {
		return clean, clean, true
	}
	if clean == "" {
		return "", s.prefix, true
	}
	return clean, s.prefix + "/" + clean, true
}

// listChildren returns immediate files and synthesized implicit directories
// directly under logicalDir ("" for vault root).
func (s *Server) listChildren(logicalDir string) ([]dirItem, error) {
	var entries []manifest.FileEntry
	var err error
	if logicalDir == "" {
		entries, err = s.idx.ListAllEntries(false)
	} else {
		entries, err = s.idx.ListLiveChildren(logicalDir)
	}
	if err != nil {
		return nil, err
	}

	seen := make(map[string]dirItem)
	prefixSlash := ""
	if logicalDir != "" {
		prefixSlash = logicalDir + "/"
	}
	for _, ent := range entries {
		if ent.Kind == manifest.KindTombstone {
			continue
		}
		if prefixSlash != "" && !strings.HasPrefix(ent.Path, prefixSlash) {
			continue
		}
		rem := strings.TrimPrefix(ent.Path, prefixSlash)
		if rem == "" {
			continue
		}
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			dirName := rem[:slash]
			if existing, ok := seen[dirName]; !ok || !existing.IsDir {
				seen[dirName] = dirItem{
					Name:    dirName,
					IsDir:   true,
					ModTime: time.Unix(0, ent.ModTimeNS),
					Href:    escapeSegment(dirName) + "/",
				}
			}
			continue
		}
		if ent.Kind == manifest.KindDir {
			seen[rem] = dirItem{
				Name:    rem,
				IsDir:   true,
				ModTime: time.Unix(0, ent.ModTimeNS),
				Href:    escapeSegment(rem) + "/",
			}
		} else {
			seen[rem] = dirItem{
				Name:      rem,
				IsDir:     false,
				Size:      ent.Size,
				ModTime:   time.Unix(0, ent.ModTimeNS),
				Entry:     ent,
				HumanSize: formatHumanBytes(ent.Size),
				Href:      escapeSegment(rem),
			}
		}
	}

	out := make([]dirItem, 0, len(seen))
	for _, it := range seen {
		if logicalDir != "" {
			relDir := strings.TrimPrefix(strings.TrimPrefix(logicalDir, s.prefix), "/")
			if relDir != "" {
				it.FullPath = relDir + "/" + it.Name
			} else {
				it.FullPath = it.Name
			}
		} else {
			it.FullPath = it.Name
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func escapeSegment(seg string) string {
	return url.PathEscape(seg)
}

func escapeHrefPath(rel string, isDir bool) string {
	if rel == "" {
		return "/"
	}
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	out := "/" + strings.Join(parts, "/")
	if isDir {
		out += "/"
	}
	return out
}

func formatHumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
