package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"

	"golang.org/x/term"
)

func zeroBytes(b []byte) {
	clear(b)
}

func trimSingleNewline(b []byte) []byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	b = bytes.TrimSuffix(b, []byte("\r"))
	return b
}

// readPassphrase acquires a passphrase safely without echo on TTYs, restoring
// terminal state via defer on any exit or interrupt.
func readPassphrase(streams IOStreams, prompt string, keyStdin bool, confirm bool) ([]byte, error) {
	if keyStdin {
		line, err := bufio.NewReader(streams.In).ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, usageErr("failed to read passphrase from stdin: %v", err)
		}
		pw := trimSingleNewline(line)
		if len(pw) == 0 {
			return nil, usageErr("empty passphrase from stdin")
		}
		return pw, nil
	}
	if !streams.IsTTYIn {
		return nil, usageErr("no encryption key configured and stdin is not a TTY (set GHDRIVE_KEY, GHDRIVE_KEY_FILE, or --key-stdin)")
	}

	oldState, err := term.GetState(streams.InFD)
	if err != nil {
		return nil, usageErr("terminal state error: %v", err)
	}
	defer func() { _ = term.Restore(streams.InFD, oldState) }()

	fmt.Fprint(streams.Err, prompt)
	pw, err := term.ReadPassword(streams.InFD)
	fmt.Fprintln(streams.Err)
	if err != nil {
		return nil, usageErr("failed to read passphrase: %v", err)
	}
	if len(pw) == 0 {
		return nil, usageErr("passphrase cannot be empty")
	}

	if confirm {
		fmt.Fprint(streams.Err, "Confirm passphrase: ")
		pw2, err := term.ReadPassword(streams.InFD)
		fmt.Fprintln(streams.Err)
		if err != nil {
			zeroBytes(pw)
			return nil, usageErr("failed to read confirmation: %v", err)
		}
		defer zeroBytes(pw2)
		if !bytes.Equal(pw, pw2) {
			zeroBytes(pw)
			return nil, usageErr("passphrases do not match")
		}
	}
	return pw, nil
}

// confirmAction prompts [y/N] on a TTY, or requires --yes on non-TTY.
func confirmAction(streams IOStreams, yes bool, prompt string) error {
	if yes {
		return nil
	}
	if !streams.IsTTYIn {
		return usageErr("confirmation required on non-TTY stdin (pass --yes)")
	}
	fmt.Fprintf(streams.Err, "%s [y/N]: ", prompt)
	line, err := bufio.NewReader(streams.In).ReadString('\n')
	if err != nil && err != io.EOF {
		return usageErr("failed to read confirmation: %v", err)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return usageErr("aborted by user")
	}
	return nil
}
