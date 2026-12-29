package engine

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// RunTempDir owns an isolated per-run temporary directory under CacheDir/tmp
// guarded by an advisory flock file so CleanupTemp never deletes live sibling runs.
type RunTempDir struct {
	Path      string
	lockPath  string
	lockFile  *os.File
	maxBytes  int64
	mu        sync.Mutex
	usedBytes int64
	cond      *sync.Cond
	closed    bool
}

// NewRunTempDir creates CacheDir/tmp/run-<pid>-<rand>/ (0700) with a held flock.
func NewRunTempDir(baseDir string, maxBytes int64) (*RunTempDir, error) {
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return nil, err
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	name := fmt.Sprintf("run-%d-%s", os.Getpid(), hex.EncodeToString(rnd[:]))
	dir := filepath.Join(baseDir, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, ".lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	r := &RunTempDir{
		Path:     dir,
		lockPath: lockPath,
		lockFile: lf,
		maxBytes: maxBytes,
	}
	r.cond = sync.NewCond(&r.mu)
	return r, nil
}

// Close removes the per-run directory and releases its flock.
func (r *RunTempDir) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.cond.Broadcast()
	r.mu.Unlock()

	_ = os.RemoveAll(r.Path)
	if r.lockFile != nil {
		_ = syscall.Flock(int(r.lockFile.Fd()), syscall.LOCK_UN)
		_ = r.lockFile.Close()
	}
	return nil
}

func (r *RunTempDir) reserveDisk(n int64) {
	if r == nil || r.maxBytes <= 0 || n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for !r.closed && r.usedBytes > 0 && r.usedBytes+n > r.maxBytes {
		r.cond.Wait()
	}
	r.usedBytes += n
}

func (r *RunTempDir) releaseDisk(n int64) {
	if r == nil || n <= 0 {
		return
	}
	r.mu.Lock()
	r.usedBytes -= n
	if r.usedBytes < 0 {
		r.usedBytes = 0
	}
	r.cond.Signal()
	r.mu.Unlock()
}

// CleanupTemp prunes unlocked sibling run-* directories older than maxAge.
func CleanupTemp(baseDir string, maxAge time.Duration) int {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		dir := filepath.Join(baseDir, e.Name())
		lockPath := filepath.Join(dir, ".lock")
		lf, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
		if err == nil {
			err = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err != nil {
				// Live sibling process holds lock; skip.
				_ = lf.Close()
				continue
			}
			_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
			_ = lf.Close()
		}
		if err := os.RemoveAll(dir); err == nil {
			removed++
		}
	}
	return removed
}

// TempBuffer stores bytes in RAM up to ramLimit and transparently spills to a
// 0600 file inside RunTempDir above that threshold. It implements io.Writer and
// yields an io.ReadSeeker via Reader().
type TempBuffer struct {
	run      *RunTempDir
	ramLimit int64
	mem      bytes.Buffer
	file     *os.File
	path     string
	spilled  bool
	size     int64
	diskHeld int64
	closed   bool
}

// NewTempBuffer creates a bounded staging buffer.
func NewTempBuffer(run *RunTempDir, ramLimit int64) *TempBuffer {
	if ramLimit <= 0 {
		ramLimit = DefaultMaxRAMBuffer
	}
	return &TempBuffer{
		run:      run,
		ramLimit: ramLimit,
	}
}

// Write appends p to the buffer, spilling to disk if size exceeds ramLimit.
func (b *TempBuffer) Write(p []byte) (int, error) {
	if b.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !b.spilled && int64(b.mem.Len())+int64(len(p)) <= b.ramLimit {
		n, err := b.mem.Write(p)
		b.size += int64(n)
		return n, err
	}
	if !b.spilled {
		if err := b.spill(int64(b.mem.Len()) + int64(len(p))); err != nil {
			return 0, err
		}
	}
	if b.run != nil {
		b.run.reserveDisk(int64(len(p)))
		b.diskHeld += int64(len(p))
	}
	n, err := b.file.Write(p)
	b.size += int64(n)
	return n, err
}

func (b *TempBuffer) spill(initial int64) error {
	var dir string
	if b.run != nil {
		dir = b.run.Path
		b.run.reserveDisk(int64(b.mem.Len()))
		b.diskHeld += int64(b.mem.Len())
	}
	f, err := os.CreateTemp(dir, "ghd-stage-*")
	if err != nil {
		return err
	}
	_ = f.Chmod(0600)
	if b.mem.Len() > 0 {
		if _, err := f.Write(b.mem.Bytes()); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return err
		}
	}
	b.mem.Reset()
	b.file = f
	b.path = f.Name()
	b.spilled = true
	return nil
}

// Size returns the total bytes written.
func (b *TempBuffer) Size() int64 { return b.size }

// Spilled reports whether data spilled to disk.
func (b *TempBuffer) Spilled() bool { return b.spilled }

// Path returns the temp file path if spilled, or "".
func (b *TempBuffer) Path() string { return b.path }

// Reader returns an io.ReadSeeker rewound to offset 0.
func (b *TempBuffer) Reader() (io.ReadSeeker, error) {
	if b.closed {
		return nil, os.ErrClosed
	}
	if !b.spilled {
		return bytes.NewReader(b.mem.Bytes()), nil
	}
	if _, err := b.file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return b.file, nil
}

// Close releases memory, disk accounting, and deletes any spilled temp file.
func (b *TempBuffer) Close() error {
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	b.mem.Reset()
	var err error
	if b.file != nil {
		err = b.file.Close()
		b.file = nil
	}
	if b.path != "" {
		_ = os.Remove(b.path)
		b.path = ""
	}
	if b.run != nil && b.diskHeld > 0 {
		b.run.releaseDisk(b.diskHeld)
		b.diskHeld = 0
	}
	return err
}
