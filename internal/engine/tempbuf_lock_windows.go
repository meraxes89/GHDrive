//go:build windows

package engine

import "os"

func tryLockFile(_ *os.File) error {
	return nil
}

func unlockFile(_ *os.File) {}
