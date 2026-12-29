package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultConfigFilePath returns the global per-user GHDrive config file path:
//   - Linux / Termux: $XDG_CONFIG_HOME/ghdrive/config.env (or ~/.config/ghdrive/config.env)
//   - Windows:        %APPDATA%\ghdrive\config.env
func DefaultConfigFilePath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			return "", fmt.Errorf("cannot determine user config directory: %v", err)
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ghdrive", "config.env"), nil
}

// FormatEnvValue encodes val so ParseDotEnv reproduces it bit-for-bit.
// Uses single quotes when val contains no single quotes or control newlines/returns;
// otherwise uses double quotes with escaping for \, ", \n, \r, and \t.
func FormatEnvValue(val string) string {
	if !strings.ContainsAny(val, "'\n\r") {
		return "'" + val + "'"
	}
	var b strings.Builder
	b.Grow(len(val) + 2)
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// EnvPatch describes a surgical update to an env file.
type EnvPatch struct {
	Set    map[string]string // Keys to insert or replace (must match POSIX env key syntax)
	Delete []string          // Keys to remove if present
}

// UpdateEnvKeys applies patch to path while preserving existing unrelated keys
// and comments, verifies round-trip equality with ParseDotEnv, and writes
// atomically (0700 parent dir, 0600 file, temp + fsync + rename + fsync dir).
func UpdateEnvKeys(path string, patch EnvPatch) error {
	if path == "" {
		return fmt.Errorf("env file path cannot be empty")
	}
	for k := range patch.Set {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("invalid env key name %q", k)
		}
	}
	delSet := make(map[string]bool, len(patch.Delete))
	for _, k := range patch.Delete {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("invalid env key name %q", k)
		}
		if _, overriding := patch.Set[k]; !overriding {
			delSet[k] = true
		}
	}

	var existing string
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
	} else {
		existing = string(data)
	}

	var outLines []string
	written := make(map[string]bool, len(patch.Set))

	if existing == "" {
		outLines = append(outLines, "# GHDrive configuration (mode 0600 — do not commit or share)")
	} else {
		lines := strings.Split(existing, "\n")
		// Drop trailing empty element introduced by final '\n'.
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		for _, rawLine := range lines {
			trimmed := strings.TrimSpace(rawLine)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				outLines = append(outLines, rawLine)
				continue
			}
			work := trimmed
			if strings.HasPrefix(work, "export ") {
				work = strings.TrimSpace(strings.TrimPrefix(work, "export "))
			}
			key, _, ok := strings.Cut(work, "=")
			key = strings.TrimSpace(key)
			if !ok || !envKeyRe.MatchString(key) {
				outLines = append(outLines, rawLine)
				continue
			}
			if delSet[key] {
				continue
			}
			if val, replace := patch.Set[key]; replace {
				outLines = append(outLines, key+"="+FormatEnvValue(val))
				written[key] = true
				continue
			}
			outLines = append(outLines, rawLine)
		}
	}

	// Append new keys in deterministic sorted order.
	var addKeys []string
	for k := range patch.Set {
		if !written[k] {
			addKeys = append(addKeys, k)
		}
	}
	sort.Strings(addKeys)
	for _, k := range addKeys {
		outLines = append(outLines, k+"="+FormatEnvValue(patch.Set[k]))
	}

	content := strings.Join(outLines, "\n") + "\n"

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".ghdrive-env-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	// Round-trip verify through S1's ParseDotEnv before replacing destination.
	roundTrip, err := ParseDotEnv(tmpName)
	if err != nil {
		return fmt.Errorf("env round-trip parse failed: %w", err)
	}
	for k, want := range patch.Set {
		if got, ok := roundTrip[k]; !ok || got != want {
			return fmt.Errorf("env round-trip mismatch for key %s", k)
		}
	}
	for k := range delSet {
		if _, exists := roundTrip[k]; exists {
			return fmt.Errorf("env round-trip failed to delete key %s", k)
		}
	}

	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	_ = syncDir(dir)
	return nil
}
