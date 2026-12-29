//go:build windows

package config

import (
	"errors"
	"syscall"
)

// syncDir is a no-op on Windows because calling Sync on a directory handle fails.
func syncDir(_ string) error {
	return nil
}

// withFileLock runs fn under the in-process mutex (Windows cross-process locking
// can be added later with LockFileEx if needed).
func withFileLock(_ string, fn func() error) error {
	return fn()
}

// isSharingViolation reports Windows ERROR_SHARING_VIOLATION (32) or
// ERROR_LOCK_VIOLATION (33), which can occur briefly when reading a file
// concurrently with an atomic os.Rename.
func isSharingViolation(err error) bool {
	return errors.Is(err, syscall.Errno(32)) || errors.Is(err, syscall.Errno(33))
}
