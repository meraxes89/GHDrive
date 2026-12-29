package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	deviceIDFileName   = "device_id"
	deviceIDLockName   = ".device_id.lock"
	deviceIDByteLength = 8 // 16 lowercase hex chars
)

var deviceIDMu sync.Mutex

// loadOrCreateDeviceID returns the persisted device ID from stateDir/device_id,
// generating one atomically and race-free if absent.
//
// Race-free protocol:
//  1. Fast path: read & validate stateDir/device_id without locking.
//  2. On os.ErrNotExist, serialize writers via in-process mutex + OS advisory
//     file lock (flock on Unix; Android SELinux blocks hard links via os.Link).
//  3. Double-check stateDir/device_id under the lock.
//  4. Write + fsync to a temp file in stateDir, atomically rename into place,
//     and fsync the parent directory. Readers never observe a partial file.
func loadOrCreateDeviceID(stateDir string, persist bool) (string, error) {
	path := filepath.Join(stateDir, deviceIDFileName)

	if id, err := readAndValidateDeviceID(path); err == nil {
		return id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if !persist {
		return generateDeviceID()
	}

	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("create state dir %s: %w", stateDir, err)
	}

	deviceIDMu.Lock()
	defer deviceIDMu.Unlock()

	var createdID string
	err := withFileLock(filepath.Join(stateDir, deviceIDLockName), func() error {
		// Re-check under the lock in case another goroutine/process won the race.
		if id, err := readAndValidateDeviceID(path); err == nil {
			createdID = id
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		id, err := generateDeviceID()
		if err != nil {
			return err
		}

		tmp, err := os.CreateTemp(stateDir, ".device_id.tmp.*")
		if err != nil {
			return fmt.Errorf("create temp device ID file in %s: %w", stateDir, err)
		}
		tmpPath := tmp.Name()
		cleanupTmp := true
		defer func() {
			if cleanupTmp {
				_ = os.Remove(tmpPath)
			}
		}()

		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp device ID file: %w", err)
		}
		if _, err := tmp.WriteString(id + "\n"); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("write temp device ID file: %w", err)
		}
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("sync temp device ID file: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("close temp device ID file: %w", err)
		}

		if err := os.Rename(tmpPath, path); err != nil {
			return fmt.Errorf("rename device ID file %s: %w", path, err)
		}
		cleanupTmp = false

		if err := syncDir(stateDir); err != nil {
			return fmt.Errorf("sync state dir %s: %w", stateDir, err)
		}
		createdID = id
		return nil
	})
	if err != nil {
		return "", err
	}
	return createdID, nil
}

func generateDeviceID() (string, error) {
	raw := make([]byte, deviceIDByteLength)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate device ID: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func readAndValidateDeviceID(path string) (string, error) {
	var data []byte
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		data, err = os.ReadFile(path)
		if err == nil || !isSharingViolation(err) {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Millisecond)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "", fmt.Errorf("read device ID %s: %w", path, err)
	}
	id := strings.TrimSpace(string(data))
	if !deviceIDRe.MatchString(id) {
		return "", fmt.Errorf("%w: corrupt device ID in %s: %q", ErrInvalidDeviceID, path, id)
	}
	return id, nil
}
