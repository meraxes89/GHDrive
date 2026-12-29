//go:build !windows

package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// FileLock holds an exclusive advisory flock on manifest.lock.
type FileLock struct {
	f *os.File
}

// AcquireLock acquires an exclusive advisory lock on <stateDir>/manifest.lock.
// Uses syscall.Flock (Termux/Android SELinux compatible — never os.Link).
func AcquireLock(stateDir string) (*FileLock, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(stateDir, "manifest.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%w: flock %s: %v", ErrLockBusy, lockPath, err)
	}
	return &FileLock{f: f}, nil
}

// Release releases the advisory flock and closes the file descriptor.
func (l *FileLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}
