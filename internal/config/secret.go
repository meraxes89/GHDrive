package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Secret wraps sensitive string values so they cannot accidentally leak via
// fmt formatting, structured logging (slog), or JSON marshaling.
type Secret struct {
	val string
}

// NewSecret wraps a raw string in a Secret.
func NewSecret(v string) Secret { return Secret{val: v} }

// Expose returns the underlying secret value. Callers should only invoke this
// at the exact boundary where the secret is needed (e.g. HTTP auth header or KDF).
func (s Secret) Expose() string { return s.val }

// IsEmpty reports whether the wrapped value is empty.
func (s Secret) IsEmpty() bool { return s.val == "" }

// String implements fmt.Stringer.
func (s Secret) String() string { return s.redacted() }

// GoString implements fmt.GoStringer.
func (s Secret) GoString() string { return s.redacted() }

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.redacted()) }

// MarshalJSON implements json.Marshaler.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + s.redacted() + `"`), nil }

func (s Secret) redacted() string {
	if s.val == "" {
		return "<empty>"
	}
	return "<redacted>"
}

// loadSecretFile reads a secret from a file path, expanding "~/", checking
// permissions on Unix, and trimming only trailing CR/LF characters so
// intentional whitespace inside passphrases is preserved.
func loadSecretFile(rawPath string, strictPerms bool, warn func(string)) (Secret, error) {
	expanded, err := expandHome(rawPath)
	if err != nil {
		return Secret{}, fmt.Errorf("expand secret file %q: %w", rawPath, err)
	}
	clean := filepath.Clean(expanded)

	info, err := os.Stat(clean)
	if err != nil {
		return Secret{}, fmt.Errorf("stat secret file %q: %w", clean, err)
	}
	if info.IsDir() {
		return Secret{}, fmt.Errorf("secret file %q is a directory", clean)
	}

	if err := checkFilePerms(clean, info.Mode().Perm(), strictPerms, warn); err != nil {
		return Secret{}, err
	}

	data, err := os.ReadFile(clean)
	if err != nil {
		return Secret{}, fmt.Errorf("read secret file %q: %w", clean, err)
	}

	// Trim only trailing CR/LF; preserve intentional leading/trailing spaces.
	val := strings.TrimRight(string(data), "\r\n")
	return NewSecret(val), nil
}

func checkFilePerms(path string, perm os.FileMode, strict bool, warn func(string)) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if perm&0o077 == 0 {
		return nil
	}
	msg := fmt.Sprintf("file %q has overly permissive mode %04o (expected 0600 or stricter)", path, perm)
	if strict {
		return fmt.Errorf("%w: %s", ErrInsecurePermissions, msg)
	}
	if warn != nil {
		warn(msg)
	}
	return nil
}
