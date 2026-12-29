//go:build !windows

package update

import (
	"os"
	"path/filepath"
)

func atomicSwapBinary(stagedPath, realExePath string) error {
	if err := os.Rename(stagedPath, realExePath); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(realExePath)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
