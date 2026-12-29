//go:build windows

package config

// syncDir is a no-op on Windows because calling Sync on a directory handle fails.
func syncDir(_ string) error {
	return nil
}

// withFileLock runs fn under the in-process mutex (Windows cross-process locking
// can be added later with LockFileEx if needed).
func withFileLock(_ string, fn func() error) error {
	return fn()
}
