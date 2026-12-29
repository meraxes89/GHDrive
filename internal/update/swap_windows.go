//go:build windows

package update

import (
	"fmt"
	"os"
)

func atomicSwapBinary(stagedPath, realExePath string) error {
	oldPath := realExePath + ".old"
	_ = os.Remove(oldPath)
	if err := os.Rename(realExePath, oldPath); err != nil {
		return fmt.Errorf("update: move current binary aside: %w", err)
	}
	if err := os.Rename(stagedPath, realExePath); err != nil {
		// Roll back immediately so ghdrive.exe is never missing.
		_ = os.Rename(oldPath, realExePath)
		return fmt.Errorf("update: install new binary (rolled back): %w", err)
	}
	return nil
}
