package gui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/engine"
)

const (
	coalesceMaxFiles      = 64
	coalesceMaxBytes      = 64 << 20 // 64 MiB pack target
	coalesceImmediateSize = 16 << 20 // >= 16 MiB flushes immediately
)

type uploadRequest struct {
	tmpFile     string
	logicalPath string
	size        int64
	done        chan error
}

// UploadCoalescer batches concurrent HTTP multipart uploads into a single
// engine.Push call so drag-and-drop produces packed blobs + 1 manifest event
// instead of 1 GitHub asset per file. Every caller blocks until durability.
type UploadCoalescer struct {
	server *Server
	window time.Duration

	mu      sync.Mutex
	pending []*uploadRequest
	bytes   int64
	timer   *time.Timer
	closed  bool
	wg      sync.WaitGroup
}

// NewUploadCoalescer creates a coalescer bound to server.
func NewUploadCoalescer(s *Server, window time.Duration) *UploadCoalescer {
	if window <= 0 {
		window = 50 * time.Millisecond
	}
	return &UploadCoalescer{
		server: s,
		window: window,
	}
}

// Enqueue submits a staged temp file and blocks until the batch commits or ctx cancels.
func (c *UploadCoalescer) Enqueue(ctx context.Context, tmpFile, logicalPath string, size int64) error {
	req := &uploadRequest{
		tmpFile:     tmpFile,
		logicalPath: logicalPath,
		size:        size,
		done:        make(chan error, 1),
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = os.Remove(tmpFile)
		return errors.New("gui: upload coalescer is shutting down")
	}
	c.pending = append(c.pending, req)
	c.bytes += size

	shouldFlushNow := len(c.pending) >= coalesceMaxFiles || c.bytes >= coalesceMaxBytes || size >= coalesceImmediateSize
	if shouldFlushNow {
		if c.timer != nil {
			c.timer.Stop()
			c.timer = nil
		}
		batch := c.takeBatchLocked()
		c.wg.Add(1)
		c.mu.Unlock()
		go func() {
			defer c.wg.Done()
			c.flushBatch(batch)
		}()
	} else {
		if c.timer == nil {
			c.timer = time.AfterFunc(c.window, c.onTimer)
		}
		c.mu.Unlock()
	}

	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops new timer scheduling and waits for any in-flight batches to finish.
func (c *UploadCoalescer) Close() {
	c.mu.Lock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	rem := c.takeBatchLocked()
	c.mu.Unlock()

	if len(rem) > 0 {
		for _, req := range rem {
			_ = os.Remove(req.tmpFile)
			req.done <- errors.New("gui: server shutting down")
		}
	}
	c.wg.Wait()
}

func (c *UploadCoalescer) onTimer() {
	c.mu.Lock()
	c.timer = nil
	if len(c.pending) == 0 || c.closed {
		c.mu.Unlock()
		return
	}
	batch := c.takeBatchLocked()
	c.wg.Add(1)
	c.mu.Unlock()

	defer c.wg.Done()
	c.flushBatch(batch)
}

func (c *UploadCoalescer) takeBatchLocked() []*uploadRequest {
	batch := c.pending
	c.pending = nil
	c.bytes = 0
	return batch
}

func (c *UploadCoalescer) flushBatch(batch []*uploadRequest) {
	if len(batch) == 0 {
		return
	}
	baseDir := c.server.cfg.CacheDir
	if baseDir != "" {
		_ = os.MkdirAll(baseDir, 0o700)
	}
	batchDir, err := os.MkdirTemp(baseDir, "ghdrive-gui-batch-*")
	if err != nil {
		for _, req := range batch {
			_ = os.Remove(req.tmpFile)
			req.done <- err
		}
		return
	}
	defer func() { _ = os.RemoveAll(batchDir) }()

	staged := make([]*uploadRequest, 0, len(batch))
	for _, req := range batch {
		dest := filepath.Join(batchDir, filepath.FromSlash(req.logicalPath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			_ = os.Remove(req.tmpFile)
			req.done <- err
			continue
		}
		if err := moveFile(req.tmpFile, dest); err != nil {
			_ = os.Remove(req.tmpFile)
			req.done <- err
			continue
		}
		staged = append(staged, req)
	}
	if len(staged) == 0 {
		return
	}

	c.server.vault.mutateMu.Lock()
	defer c.server.vault.mutateMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// Sync first inside guarded push (engine.Push runs outboxGuardedSync when SyncFirst is true).
	res, err := c.server.deps.Engine.Push(ctx, engine.PushOptions{
		LocalRoot:    batchDir,
		RemotePrefix: "",
		SyncFirst:    engine.BoolPtr(true),
		NoIgnore:     true,
	})
	c.server.invalidateAboutCache()

	if err == nil && len(res.Errors) > 0 {
		err = fmt.Errorf("upload failed for %d file(s): %s", len(res.Errors), res.Errors[0].Error())
	}
	paths := make([]string, 0, len(staged))
	for _, req := range staged {
		paths = append(paths, req.logicalPath)
		c.server.jobs.RecordTransferred(TransferredItem{
			Name:  req.logicalPath,
			Size:  req.size,
			Bytes: req.size,
			Group: "gui/upload",
			Error: errString(err),
		})
		req.done <- err
	}
	if err == nil && c.server.bus != nil && len(paths) > 0 {
		c.server.bus.Publish(EventVaultMutated, map[string]any{"paths": paths})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Fallback cross-device copy if CacheDir != os.TempDir().
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}

func (s *Server) rcUploadFile(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.ReadWrite {
		writeRCError(w, http.StatusForbidden, "server is running in read-only mode")
		return
	}
	q := r.URL.Query()
	tgt, err := ParseRCPath(q.Get("fs"), q.Get("remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "uploads are only allowed to ghdrive: remote")
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		writeRCError(w, http.StatusBadRequest, "expected multipart/form-data upload: "+err.Error())
		return
	}

	baseTmp := s.cfg.CacheDir
	if baseTmp != "" {
		_ = os.MkdirAll(baseTmp, 0o700)
	}

	var uploaded int
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeRCError(w, http.StatusBadRequest, "read multipart part: "+err.Error())
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		fileName := strings.TrimSpace(part.FileName())
		if fileName == "" || fileName == "." || fileName == ".." || strings.ContainsAny(fileName, "/\\\x00") {
			_ = part.Close()
			writeRCError(w, http.StatusBadRequest, "invalid uploaded filename")
			return
		}
		logical := fileName
		if tgt.Path != "" {
			logical = path.Join(tgt.Path, fileName)
		}
		if _, err := ParseRCPath("ghdrive:", logical); err != nil {
			_ = part.Close()
			writeRCError(w, http.StatusBadRequest, err.Error())
			return
		}

		tmp, err := os.CreateTemp(baseTmp, "ghdrive-gui-up-*")
		if err != nil {
			_ = part.Close()
			writeRCError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = tmp.Chmod(0o600)
		tmpName := tmp.Name()

		limited := io.LimitReader(part, s.cfg.MaxUploadBytes+1)
		n, copyErr := io.Copy(tmp, limited)
		_ = part.Close()
		closeErr := tmp.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(tmpName)
			writeRCError(w, http.StatusInternalServerError, "failed to stage upload")
			return
		}
		if n > s.cfg.MaxUploadBytes {
			_ = os.Remove(tmpName)
			writeRCError(w, http.StatusRequestEntityTooLarge, "uploaded file exceeds MaxUploadBytes")
			return
		}

		if err := s.coalescer.Enqueue(r.Context(), tmpName, logical, n); err != nil {
			writeRCError(w, http.StatusInternalServerError, err.Error())
			return
		}
		uploaded++
	}

	if uploaded == 0 {
		writeRCError(w, http.StatusBadRequest, "no 'file' part found in multipart upload")
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"uploaded": uploaded})
}
