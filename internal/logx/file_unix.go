//go:build !windows

package logx

import (
	"fmt"
	"os"
)

func tightenLogFilePerms(f *os.File, path string, onError func(error)) {
	info, err := f.Stat()
	if err != nil {
		return
	}
	if info.Mode().Perm()&0o077 != 0 {
		if cerr := f.Chmod(0o600); cerr != nil && onError != nil {
			onError(fmt.Errorf("tighten permissions on log file %s: %w", path, cerr))
		}
	}
}
