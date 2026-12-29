//go:build windows

package manifest

import (
	"os"
	"path/filepath"
)

// FileLock is a no-op stub on Windows (production target is Unix/Android/Linux).
type FileLock struct {
	f *os.File
}

func AcquireLock(stateDir string) (*FileLock, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "manifest.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	return &FileLock{f: f}, nil
}

func (l *FileLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return f.Close()
}
