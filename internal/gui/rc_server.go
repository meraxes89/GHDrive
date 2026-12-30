package gui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/bwlimit"
	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/serve"
	"github.com/meraxes89/GHDrive/internal/storage"
)

const (
	defaultFrameCacheBytes = 64 << 20
	defaultMaxUploadBytes  = 2 << 30
	defaultMaxZipEntries   = 10_000
	defaultMaxZipBytes     = 10 << 30
	maxRCBodyBytes         = 1 << 20 // 1 MiB JSON body cap
)

// BuildMetadata describes the running GHDrive binary version.
type BuildMetadata struct {
	Version string
	Commit  string
	Date    string
}

// Config configures the embedded GHDrive web GUI and RC adapter.
type Config struct {
	Addr             string        // Default "127.0.0.1:0"
	User             string        // Default "ghdrive"
	Pass             config.Secret // Auto-generated 24-byte base64url when empty
	ReadWrite        bool          // Default true (opt-out via --read-only)
	AllowLocalRoot   string        // Default "" (disabled)
	DenyLocalDirs    []string      // Auto-populated with ConfigDir, StateDir, CacheDir
	AllowHosts       []string      // Extra Host headers for reverse proxies
	TLSCertFile      string        // Optional HTTPS cert
	TLSKeyFile       string        // Optional HTTPS key
	GUIPath          string        // Optional external dir or .zip overriding embedded dist.zip
	CacheDir         string        // Staging temp dir for coalesced uploads
	FrameCacheBytes  int64         // Default 64 MiB (zeroed on Close)
	MaxUploadBytes   int64         // Default 2 GiB per uploaded file
	CoalesceWindow   time.Duration // Default 300ms
	MaxConcurrentJob int           // Default 2
	MaxActiveServes  int           // Default 8
	ServeIdleTTL     time.Duration // Default 5m
	MaxZipEntries    int           // Default 10_000
	MaxZipBytes      int64         // Default 10 GiB
	SyncInterval     time.Duration // Default 0 (disabled)
	Logger           *slog.Logger
}

// Deps supplies runtime dependencies wired by internal/cli.
type Deps struct {
	Engine      *engine.Engine
	Manifest    *manifest.Manager
	Index       *manifest.Index
	Store       storage.BlobStore
	BW          *bwlimit.DualLimiter
	SyncGuarded func(ctx context.Context) error
	BuildInfo   BuildMetadata
}

// Server serves the embedded rclone-web SPA and RC JSON-RPC API on a single port.
type Server struct {
	cfg          Config
	deps         Deps
	logger       *slog.Logger
	jail         *LocalJail
	cache        *engine.FrameCache
	jobs         *JobManager
	serves       *EphemeralServeManager
	spa          http.Handler
	cleanupSPA   func() error
	allowedHosts map[string]struct{}
	userSum      [32]byte
	passSum      [32]byte
	generatedPw  string // Only stored in memory for initial stderr display, never logged
	tlsCfg       *tls.Config
	mutateMu     sync.Mutex

	mu        sync.Mutex
	boundAddr string
	aboutAt   time.Time
	aboutUsed int64
	httpSrv   *http.Server
	coalescer *UploadCoalescer
}

// NewServer validates configuration and initializes all GUI subsystems.
func NewServer(cfg Config, deps Deps) (*Server, error) {
	if deps.Index == nil {
		return nil, errors.New("gui: Index is required")
	}
	if deps.Engine == nil {
		return nil, errors.New("gui: Engine is required")
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	if cfg.User == "" {
		cfg.User = "ghdrive"
	}
	if cfg.FrameCacheBytes <= 0 {
		cfg.FrameCacheBytes = defaultFrameCacheBytes
	}
	if cfg.MaxUploadBytes <= 0 {
		cfg.MaxUploadBytes = defaultMaxUploadBytes
	}
	if cfg.CoalesceWindow < 0 {
		cfg.CoalesceWindow = 0
	} else if cfg.CoalesceWindow == 0 {
		cfg.CoalesceWindow = 300 * time.Millisecond
	}
	if cfg.MaxConcurrentJob <= 0 {
		cfg.MaxConcurrentJob = DefaultMaxConcurrentJobs
	}
	if cfg.MaxActiveServes <= 0 {
		cfg.MaxActiveServes = 8
	}
	if cfg.ServeIdleTTL <= 0 {
		cfg.ServeIdleTTL = 5 * time.Minute
	}
	if cfg.MaxZipEntries <= 0 {
		cfg.MaxZipEntries = defaultMaxZipEntries
	}
	if cfg.MaxZipBytes <= 0 {
		cfg.MaxZipBytes = defaultMaxZipBytes
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	// Refuse non-loopback bind without explicit credentials.
	isLoopback := IsLoopbackAddr(cfg.Addr)
	if !isLoopback && cfg.Pass.IsEmpty() {
		return nil, errors.New("gui: non-loopback --addr requires explicit credentials (--pass-file or GHDRIVE_SERVE_PASS)")
	}

	var genPw string
	passStr := ""
	if cfg.Pass.IsEmpty() {
		var buf [24]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, fmt.Errorf("gui: generate ephemeral password: %w", err)
		}
		genPw = base64.RawURLEncoding.EncodeToString(buf[:])
		passStr = genPw
	} else {
		passStr = cfg.Pass.Expose()
	}

	var tlsCfg *tls.Config
	if cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
		if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
			return nil, errors.New("gui: --tls-cert and --tls-key must both be set")
		}
		cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("gui: load TLS keypair: %w", err)
		}
		tlsCfg = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
	}

	jail, err := NewLocalJail(cfg.AllowLocalRoot, cfg.DenyLocalDirs)
	if err != nil {
		return nil, fmt.Errorf("gui: init local jail: %w", err)
	}

	bundleFS, cleanup, err := OpenBundleFS(cfg.GUIPath)
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:          cfg,
		deps:         deps,
		logger:       cfg.Logger,
		jail:         jail,
		cache:        engine.NewFrameCache(cfg.FrameCacheBytes),
		jobs:         NewJobManager(cfg.MaxConcurrentJob, DefaultMaxRetainedJobs, DefaultMaxTransferred),
		spa:          NewSPAHandler(bundleFS),
		cleanupSPA:   cleanup,
		allowedHosts: serve.BuildHostAllowlist(cfg.Addr, cfg.AllowHosts),
		userSum:      sha256.Sum256([]byte(cfg.User)),
		passSum:      sha256.Sum256([]byte(passStr)),
		generatedPw:  genPw,
		tlsCfg:       tlsCfg,
	}
	s.serves = NewEphemeralServeManager(s, cfg.MaxActiveServes, cfg.ServeIdleTTL)
	s.coalescer = NewUploadCoalescer(s, cfg.CoalesceWindow)
	return s, nil
}

// EphemeralPassword returns the auto-generated session password (empty if the
// operator supplied explicit credentials).
func (s *Server) EphemeralPassword() string {
	return s.generatedPw
}

// Start binds the listener and starts serving asynchronously.
func (s *Server) Start(ctx context.Context) (string, error) {
	rawLn, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return "", fmt.Errorf("gui: listen %s: %w", s.cfg.Addr, err)
	}
	ln := rawLn
	if s.tlsCfg != nil {
		ln = tls.NewListener(rawLn, s.tlsCfg)
	}
	addr := ln.Addr().String()
	s.mu.Lock()
	s.boundAddr = addr
	// Ensure exact bound hostname is in allowlist.
	if h, _, err := net.SplitHostPort(addr); err == nil {
		h = strings.ToLower(strings.Trim(h, "[]"))
		if h != "" && h != "0.0.0.0" && h != "::" {
			s.allowedHosts[h] = struct{}{}
		}
	}
	s.httpSrv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		WriteTimeout:      0,
	}
	srv := s.httpSrv
	s.mu.Unlock()

	if s.cfg.SyncInterval > 0 && s.deps.SyncGuarded != nil {
		go func() {
			t := time.NewTicker(s.cfg.SyncInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if err := s.deps.SyncGuarded(ctx); err != nil && ctx.Err() == nil {
						s.logger.Warn("gui background sync failed", "err", err)
					}
				}
			}
		}()
	}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("gui server error", "err", err)
		}
	}()
	return addr, nil
}

// Shutdown gracefully stops the HTTP server, ephemeral serves, coalescer, and
// background jobs, and zeroes FrameCache memory.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	srv := s.httpSrv
	s.mu.Unlock()

	var err error
	if srv != nil {
		err = srv.Shutdown(ctx)
	}
	if s.serves != nil {
		s.serves.Close()
	}
	if s.coalescer != nil {
		s.coalescer.Close()
	}
	if s.jobs != nil {
		s.jobs.CancelAllAndWait()
	}
	if s.cache != nil {
		s.cache.Close()
	}
	if s.cleanupSPA != nil {
		_ = s.cleanupSPA()
	}
	return err
}

// Handler returns the root http.Handler (useful for httptest).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serve.CheckHostAllowed(r.Host, s.allowedHosts) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			s.handleRCPost(w, r)
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		serve.ApplySecurityHeaders(w, "")
		s.spa.ServeHTTP(w, r)
	})
}

func (s *Server) handleRCPost(w http.ResponseWriter, r *http.Request) {
	// CSRF check: reject cross-site POSTs even with cached Basic Auth.
	if sfs := strings.ToLower(r.Header.Get("Sec-Fetch-Site")); sfs == "cross-site" {
		writeRCError(w, http.StatusForbidden, "cross-site request blocked")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		want := s.requestOrigin(r)
		if origin != want {
			writeRCError(w, http.StatusForbidden, "forbidden origin")
			return
		}
	}

	// Constant-time Basic Auth.
	// Omit WWW-Authenticate on JSON RC endpoints so browsers show rclone-web's
	// own login form error instead of popping a duplicate native Basic Auth dialog.
	if !serve.ConstantTimeBasicAuth(r, s.userSum, s.passSum) {
		writeRCError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	serve.ApplySecurityHeaders(w, "")

	callPath := strings.TrimPrefix(r.URL.Path, "/")
	callPath = strings.TrimPrefix(callPath, "rc/")
	// Normalize accidental double slashes.
	callPath = strings.Trim(callPath, "/")

	// Uploadfile streams multipart/form-data directly to disk.
	if callPath == "operations/uploadfile" {
		s.rcUploadFile(w, r)
		return
	}

	params, err := parseRCParams(r)
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.dispatchRC(w, r, callPath, params)
}

func (s *Server) bindHost() string {
	s.mu.Lock()
	addr := s.boundAddr
	s.mu.Unlock()
	if addr == "" {
		addr = s.cfg.Addr
	}
	h, _, err := net.SplitHostPort(addr)
	if err != nil || h == "" {
		return "127.0.0.1"
	}
	return h
}

func (s *Server) guiOrigin() string {
	scheme := "http"
	if s.tlsCfg != nil {
		scheme = "https"
	}
	s.mu.Lock()
	addr := s.boundAddr
	s.mu.Unlock()
	if addr == "" {
		addr = s.cfg.Addr
	}
	return scheme + "://" + addr
}

func (s *Server) requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || s.tlsCfg != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *Server) invalidateAboutCache() {
	s.mu.Lock()
	s.aboutAt = time.Time{}
	s.mu.Unlock()
}

// IsLoopbackAddr reports whether addr binds strictly to a loopback host.
func IsLoopbackAddr(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func parseRCParams(r *http.Request) (map[string]any, error) {
	params := make(map[string]any)
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[k] = vals[0]
		}
	}
	if r.Body == nil || r.ContentLength == 0 {
		return params, nil
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") || ct == "" {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRCBodyBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read request body: %w", err)
		}
		if len(body) > maxRCBodyBytes {
			return nil, errors.New("request body exceeds 1 MiB limit")
		}
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			var decoded map[string]any
			if err := json.Unmarshal(body, &decoded); err != nil {
				return nil, fmt.Errorf("invalid JSON body: %w", err)
			}
			for k, v := range decoded {
				params[k] = v
			}
		}
	}
	return params, nil
}

func paramString(p map[string]any, key string) string {
	v, ok := p[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

func paramBool(p map[string]any, key string) bool {
	v, ok := p[key]
	if !ok || v == nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		b, _ := strconv.ParseBool(t)
		return b
	default:
		return false
	}
}

func paramInt64(p map[string]any, key string) (int64, bool) {
	v, ok := p[key]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func writeRCJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRCError(w http.ResponseWriter, status int, msg string) {
	writeRCJSON(w, status, map[string]any{
		"status": status,
		"error":  msg,
	})
}
