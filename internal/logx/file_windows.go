//go:build windows

package logx

import "os"

func tightenLogFilePerms(_ *os.File, _ string, _ func(error)) {}
