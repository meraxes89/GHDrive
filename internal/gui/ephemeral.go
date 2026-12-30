package gui

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/serve"
)

var (
	ErrTooManyServes = errors.New("gui: maximum active ephemeral serves reached")
	ErrServeNotFound = errors.New("gui: serve instance not found")
)

type ephemeralServe struct {
	id         string
	addr       string
	prefix     string
	srv        *http.Server
	ln         net.Listener
	lastActive atomic.Int64
	done       chan struct{}
}

func (es *ephemeralServe) touch() {
	es.lastActive.Store(time.Now().UnixNano())
}

// EphemeralServeManager manages hardened loopback-only ephemeral HTTP servers
// created by rclone-web's /serve/start download flow.
type EphemeralServeManager struct {
	mu       sync.Mutex
	parent   *Server
	active   map[string]*ephemeralServe
	maxServe int
	idleTTL  time.Duration
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

// NewEphemeralServeManager constructs a bounded ephemeral serve manager.
func NewEphemeralServeManager(parent *Server, maxServe int, idleTTL time.Duration) *EphemeralServeManager {
	if maxServe <= 0 {
		maxServe = 8
	}
	if idleTTL <= 0 {
		idleTTL = 5 * time.Minute
	}
	m := &EphemeralServeManager{
		parent:   parent,
		active:   make(map[string]*ephemeralServe),
		maxServe: maxServe,
		idleTTL:  idleTTL,
		stopCh:   make(chan struct{}),
	}
	m.wg.Add(1)
	go m.reapLoop()
	return m
}

// Start launches a hardened ephemeral download listener strictly scoped to
// prefix within the GHDrive vault and bound to the GUI's bind host.
func (m *EphemeralServeManager) Start(prefix string, tlsCfg *tls.Config) (id, addr string, err error) {
	m.mu.Lock()
	if len(m.active) >= m.maxServe {
		m.mu.Unlock()
		return "", "", ErrTooManyServes
	}
	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		m.mu.Unlock()
		return "", "", err
	}
	id = "ghd-" + hex.EncodeToString(idBytes[:])
	bindHost := m.parent.bindHost()
	rawLn, err := net.Listen("tcp", net.JoinHostPort(bindHost, "0"))
	if err != nil {
		m.mu.Unlock()
		return "", "", fmt.Errorf("gui: listen ephemeral serve: %w", err)
	}
	ln := rawLn
	if tlsCfg != nil {
		ln = tls.NewListener(rawLn, tlsCfg)
	}
	addr = ln.Addr().String()

	es := &ephemeralServe{
		id:     id,
		addr:   addr,
		prefix: strings.Trim(prefix, "/"),
		ln:     ln,
		done:   make(chan struct{}),
	}
	es.touch()

	es.srv = &http.Server{
		Handler:           m.handler(es),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      0,
	}
	m.active[id] = es
	m.mu.Unlock()

	go func() {
		defer close(es.done)
		_ = es.srv.Serve(ln)
	}()

	return id, addr, nil
}

// List returns snapshots of all currently active ephemeral serve instances.
func (m *EphemeralServeManager) List() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]map[string]any, 0, len(m.active))
	for _, es := range m.active {
		out = append(out, map[string]any{
			"id":     es.id,
			"addr":   es.addr,
			"type":   "http",
			"params": map[string]any{"fs": VirtualRemoteName + ":" + es.prefix},
		})
	}
	return out
}

// Stop shuts down an active ephemeral serve instance by ID.
func (m *EphemeralServeManager) Stop(id string) error {
	m.mu.Lock()
	es, ok := m.active[id]
	if !ok {
		m.mu.Unlock()
		return ErrServeNotFound
	}
	delete(m.active, id)
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = es.srv.Shutdown(ctx)
	<-es.done
	return nil
}

// Close shuts down all active ephemeral listeners and stops the reaper.
func (m *EphemeralServeManager) Close() {
	select {
	case <-m.stopCh:
	default:
		close(m.stopCh)
	}
	m.mu.Lock()
	list := make([]*ephemeralServe, 0, len(m.active))
	for id, es := range m.active {
		list = append(list, es)
		delete(m.active, id)
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, es := range list {
		_ = es.srv.Shutdown(ctx)
		<-es.done
	}
	m.wg.Wait()
}

func (m *EphemeralServeManager) reapLoop() {
	defer m.wg.Done()
	interval := m.idleTTL / 2
	if interval > 30*time.Second {
		interval = 30 * time.Second
	}
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-t.C:
			cutoff := time.Now().Add(-m.idleTTL).UnixNano()
			var stale []string
			m.mu.Lock()
			for id, es := range m.active {
				if es.lastActive.Load() < cutoff {
					stale = append(stale, id)
				}
			}
			m.mu.Unlock()
			for _, id := range stale {
				_ = m.Stop(id)
			}
		}
	}
}

func (m *EphemeralServeManager) handler(es *ephemeralServe) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		es.touch()

		// DNS rebinding guard.
		if !serve.CheckHostAllowed(r.Host, m.parent.allowedHosts) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}

		// Exact-origin CORS only (never wildcard "*").
		origin := m.parent.guiOrigin()
		reqOrigin := r.Header.Get("Origin")
		if reqOrigin != "" {
			if reqOrigin != origin {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Range, Content-Type")
			w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Disposition, ETag")
		}
		if sfs := strings.ToLower(r.Header.Get("Sec-Fetch-Site")); sfs == "cross-site" {
			http.Error(w, "cross-site request blocked", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		tgt, err := ParseRCPath("ghdrive:"+es.prefix, r.URL.Path)
		if err != nil || !tgt.IsVault {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		logical := tgt.Path

		if r.URL.Query().Get("download") == "zip" {
			m.serveZip(w, r, logical)
			return
		}
		if logical == "" {
			http.NotFound(w, r)
			return
		}
		ent, exists, err := m.parent.deps.Index.Entries().Get(logical)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !exists || ent.Kind != manifest.KindFile {
			http.NotFound(w, r)
			return
		}
		serve.ServeRemoteFile(w, r, m.parent.deps.Engine, m.parent.cache, logical, ent)
	})
}

func (m *EphemeralServeManager) serveZip(w http.ResponseWriter, r *http.Request, logicalDir string) {
	entries, err := m.parent.deps.Index.Entries().ListAll(false)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	prefixSlash := ""
	if logicalDir != "" {
		prefixSlash = logicalDir + "/"
	}
	var files []manifest.FileEntry
	var totalBytes int64
	for _, ent := range entries {
		if ent.Kind != manifest.KindFile {
			continue
		}
		if prefixSlash != "" && !strings.HasPrefix(ent.Path, prefixSlash) {
			continue
		}
		files = append(files, ent)
		totalBytes += ent.Size
		if len(files) > m.parent.cfg.MaxZipEntries || totalBytes > m.parent.cfg.MaxZipBytes {
			http.Error(w, "archive exceeds configured zip limit", http.StatusRequestEntityTooLarge)
			return
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	zipName := "ghdrive.zip"
	if logicalDir != "" {
		zipName = path.Base(logicalDir) + ".zip"
	}
	zipName = strings.NewReplacer(`"`, "_", "\r", "_", "\n", "_").Replace(zipName)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, zipName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return
	}

	zw := zip.NewWriter(w)
	for _, ent := range files {
		rel := strings.TrimPrefix(ent.Path, prefixSlash)
		hdr := &zip.FileHeader{
			Name:     rel,
			Method:   zip.Store, // Zero compression CPU (ideal for Termux & media)
			Modified: time.Unix(0, ent.ModTimeNS).UTC(),
		}
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		rf, err := m.parent.deps.Engine.OpenFile(r.Context(), ent.Path, m.parent.cache)
		if err != nil {
			// Do NOT call zw.Close() — abort TCP so client detects incomplete ZIP.
			panic(http.ErrAbortHandler)
		}
		_, copyErr := io.Copy(fw, rf)
		_ = rf.Close()
		if copyErr != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if err := zw.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
}
