package gui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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
	Addr             string
	User             string
	Pass             config.Secret
	ReadWrite        bool
	AllowLocalRoot   string
	DenyLocalDirs    []string
	AllowHosts       []string
	TLSCertFile      string
	TLSKeyFile       string
	GUIPath          string
	CacheDir         string
	FrameCacheBytes  int64
	MaxUploadBytes   int64
	CoalesceWindow   time.Duration
	MaxConcurrentJob int
	MaxActiveServes  int
	ServeIdleTTL     time.Duration
	MaxZipEntries    int
	MaxZipBytes      int64
	SyncInterval     time.Duration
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

// Server is the thin HTTP host serving the embedded SPA, /rc/* adapter, and
// native /api/* seam over a shared HTTP-free VaultService and EventBus.
type Server struct {
	cfg          Config
	deps         Deps
	logger       *slog.Logger
	jail         *LocalJail
	cache        *engine.FrameCache
	jobs         *JobManager
	bus          *EventBus
	vault        *VaultService
	rc           *rcAdapter
	serves       *EphemeralServeManager
	spa          http.Handler
	cleanupSPA   func() error
	allowedHosts map[string]struct{}
	userSum      [32]byte
	passSum      [32]byte
	generatedPw  string
	tlsCfg       *tls.Config

	mu        sync.Mutex
	boundAddr string
	httpSrv   *http.Server
	coalescer *UploadCoalescer
	runCtx    context.Context
	runCancel context.CancelFunc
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

	if !IsLoopbackAddr(cfg.Addr) && cfg.Pass.IsEmpty() {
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

	bus := NewEventBus(defaultEventBufSize)
	runCtx, runCancel := context.WithCancel(context.Background())
	jobs := NewJobManager(cfg.MaxConcurrentJob, DefaultMaxRetainedJobs, DefaultMaxTransferred)
	jobs.SetEventBus(bus)
	s := &Server{
		cfg:          cfg,
		deps:         deps,
		logger:       cfg.Logger,
		jail:         jail,
		cache:        engine.NewFrameCache(cfg.FrameCacheBytes),
		jobs:         jobs,
		bus:          bus,
		vault:        newVaultService(cfg, deps, jail, bus),
		spa:          NewSPAHandler(bundleFS),
		cleanupSPA:   cleanup,
		allowedHosts: serve.BuildHostAllowlist(cfg.Addr, cfg.AllowHosts),
		userSum:      sha256.Sum256([]byte(cfg.User)),
		passSum:      sha256.Sum256([]byte(passStr)),
		generatedPw:  genPw,
		tlsCfg:       tlsCfg,
		runCtx:       runCtx,
		runCancel:    runCancel,
	}
	s.rc = newRCAdapter(s)
	s.serves = NewEphemeralServeManager(s, cfg.MaxActiveServes, cfg.ServeIdleTTL)
	s.coalescer = NewUploadCoalescer(s, cfg.CoalesceWindow)
	return s, nil
}

// EphemeralPassword returns the auto-generated session password (empty if explicit).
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
					if _, err := s.vault.Sync(ctx); err != nil && ctx.Err() == nil {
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

// Shutdown gracefully stops the HTTP server, SSE streams, ephemeral serves, coalescer, and jobs.
func (s *Server) Shutdown(ctx context.Context) error {
	// Close EventBus and cancel server-lifetime job context BEFORE httpSrv.Shutdown
	// so active SSE /api/events handlers exit immediately instead of blocking until ctx expires.
	if s.bus != nil {
		s.bus.Close()
	}
	if s.runCancel != nil {
		s.runCancel()
	}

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

func (s *Server) jobContext() context.Context {
	if s.runCtx != nil {
		return s.runCtx
	}
	return context.Background()
}

func (s *Server) checkSameOrigin(r *http.Request) bool {
	if sfs := strings.ToLower(r.Header.Get("Sec-Fetch-Site")); sfs == "cross-site" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.requestOrigin(r) {
		return false
	}
	return true
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serve.CheckHostAllowed(r.Host, s.allowedHosts) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if !s.checkSameOrigin(r) {
				writeRCError(w, http.StatusForbidden, "forbidden origin")
				return
			}
			if !serve.ConstantTimeBasicAuth(r, s.userSum, s.passSum) {
				writeRCError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			serve.ApplySecurityHeaders(w, "")
			if s.handleNativeRoute(w, r) {
				return
			}
			writeRCError(w, http.StatusNotFound, "unknown API endpoint")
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
	if !s.checkSameOrigin(r) {
		writeRCError(w, http.StatusForbidden, "forbidden origin")
		return
	}
	if !serve.ConstantTimeBasicAuth(r, s.userSum, s.passSum) {
		writeRCError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	serve.ApplySecurityHeaders(w, "")

	callPath := strings.TrimPrefix(r.URL.Path, "/")
	callPath = strings.TrimPrefix(callPath, "rc/")
	callPath = strings.Trim(callPath, "/")

	if callPath == "operations/uploadfile" {
		s.rcUploadFile(w, r)
		return
	}

	params, err := parseRCParams(r)
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.rc.dispatch(w, r, callPath, params)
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
	s.vault.InvalidateAboutCache()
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
