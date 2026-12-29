package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	// DefaultLogFileMaxSize is 50 MiB before rotating.
	DefaultLogFileMaxSize int64 = 50 * 1024 * 1024
	// DefaultLogFileMaxBackups retains .1, .2, .3 backups.
	DefaultLogFileMaxBackups = 3
)

// FileOptions configures RotatingFile.
type FileOptions struct {
	Path       string
	MaxSize    int64 // Default: 50 MiB; 0 disables rotation
	MaxBackups int   // Default: 3 (keeps .1, .2, .3); 0 keeps no backups on rotate
	OnError    func(err error)
}

// RotatingFile is a stdlib-only size-rotating append-only log file sink.
// It closes the active handle before renaming backups for Windows NTFS parity.
type RotatingFile struct {
	path       string
	maxSize    int64
	maxBackups int
	onError    func(error)
	errOnce    sync.Once

	mu     sync.Mutex
	f      *os.File
	size   int64
	isNull bool
	closed bool
}

// OpenRotatingFile verifies path is a regular file (or os.DevNull), enforces
// 0600 permissions on Unix, and opens it for append.
func OpenRotatingFile(opts FileOptions) (*RotatingFile, error) {
	if opts.Path == "" {
		return nil, fmt.Errorf("log file path must not be empty")
	}
	isNull := opts.Path == os.DevNull
	if !isNull {
		dir := filepath.Dir(opts.Path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create log directory %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(opts.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file %s: %w", opts.Path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat log file %s: %w", opts.Path, err)
	}
	if !isNull && !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("log file %s must be a regular file", opts.Path)
	}
	maxSize := opts.MaxSize
	if maxSize < 0 {
		maxSize = 0
	}
	maxBackups := opts.MaxBackups
	if maxBackups < 0 {
		maxBackups = 0
	}
	rf := &RotatingFile{
		path:       opts.Path,
		maxSize:    maxSize,
		maxBackups: maxBackups,
		onError:    opts.OnError,
		f:          f,
		size:       info.Size(),
		isNull:     isNull,
	}
	if !isNull {
		tightenLogFilePerms(f, opts.Path, rf.reportError)
	}
	return rf, nil
}

func (rf *RotatingFile) reportError(err error) {
	if rf.onError == nil || err == nil {
		return
	}
	rf.errOnce.Do(func() {
		rf.onError(err)
	})
}

// Write appends p, rotating the file first if maxSize > 0 and size+len(p) exceeds maxSize.
func (rf *RotatingFile) Write(p []byte) (int, error) {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.closed || rf.f == nil {
		return 0, os.ErrClosed
	}
	if !rf.isNull && rf.maxSize > 0 && rf.size > 0 && rf.size+int64(len(p)) > rf.maxSize {
		if err := rf.rotateLocked(); err != nil {
			rf.reportError(err)
			return 0, err
		}
	}
	n, err := rf.f.Write(p)
	rf.size += int64(n)
	if err != nil {
		rf.reportError(err)
	}
	return n, err
}

func (rf *RotatingFile) rotateLocked() error {
	if err := rf.f.Close(); err != nil {
		return fmt.Errorf("close log file for rotation: %w", err)
	}
	rf.f = nil

	if rf.maxBackups == 0 {
		_ = os.Remove(rf.path)
	} else {
		// Remove oldest backup and shift .(N-1) -> .N.
		for i := rf.maxBackups; i >= 2; i-- {
			src := fmt.Sprintf("%s.%d", rf.path, i-1)
			dst := fmt.Sprintf("%s.%d", rf.path, i)
			if _, err := os.Stat(src); err == nil {
				_ = os.Remove(dst)
				if err := os.Rename(src, dst); err != nil {
					return fmt.Errorf("rotate %s -> %s: %w", src, dst, err)
				}
			}
		}
		dst := rf.path + ".1"
		_ = os.Remove(dst)
		if err := os.Rename(rf.path, dst); err != nil {
			return fmt.Errorf("rotate %s -> %s: %w", rf.path, dst, err)
		}
	}

	f, err := os.OpenFile(rf.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("reopen log file %s: %w", rf.path, err)
	}
	rf.f = f
	rf.size = 0
	return nil
}

// Close closes the underlying file handle cleanly.
func (rf *RotatingFile) Close() error {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.closed {
		return nil
	}
	rf.closed = true
	if rf.f == nil {
		return nil
	}
	err := rf.f.Close()
	rf.f = nil
	return err
}
