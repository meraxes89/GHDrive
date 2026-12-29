package cli

import (
	"io"
	"os"

	"golang.org/x/term"
)

// IOStreams abstracts stdin/stdout/stderr and TTY detection for testability.
type IOStreams struct {
	In       io.Reader
	Out      io.Writer
	Err      io.Writer
	InFD     int
	IsTTYIn  bool
	IsTTYOut bool
	IsTTYErr bool
	NoColor  bool
}

// DefaultStreams binds to os.Stdin/os.Stdout/os.Stderr with live TTY detection.
func DefaultStreams() IOStreams {
	_, noColor := os.LookupEnv("NO_COLOR")
	return IOStreams{
		In:       os.Stdin,
		Out:      os.Stdout,
		Err:      os.Stderr,
		InFD:     int(os.Stdin.Fd()),
		IsTTYIn:  term.IsTerminal(int(os.Stdin.Fd())),
		IsTTYOut: term.IsTerminal(int(os.Stdout.Fd())),
		IsTTYErr: term.IsTerminal(int(os.Stderr.Fd())),
		NoColor:  noColor,
	}
}
