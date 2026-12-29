package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseDotEnv parses KEY=VALUE lines from an env file with default (non-strict)
// permission checking.
func ParseDotEnv(path string) (map[string]string, error) {
	return ParseDotEnvWithOptions(path, false, nil)
}

// ParseDotEnvWithOptions parses KEY=VALUE lines from an env file.
// Blank lines, # comments, optional "export " prefix, and single/double quotes
// are supported. Invalid POSIX key names and duplicate keys are rejected with
// file:line context. On Unix, files looser than 0600 trigger warn or fail with
// ErrInsecurePermissions when strictPerms is true.
func ParseDotEnvWithOptions(path string, strictPerms bool, warn func(string)) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if info, err := f.Stat(); err == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("env file %q is a directory", path)
		}
		if err := checkFilePerms(path, info.Mode().Perm(), strictPerms, warn); err != nil {
			return nil, err
		}
	}

	values := make(map[string]string)
	seen := make(map[string]int)
	scanner := bufio.NewScanner(f)
	lineNo := 0

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}

		key, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: invalid entry (missing '=')", path, lineNo)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("%s:%d: empty variable name", path, lineNo)
		}
		if !envKeyRe.MatchString(key) {
			return nil, fmt.Errorf("%s:%d: invalid variable name %q (must match %s)", path, lineNo, key, envKeyRe.String())
		}
		if prevLine, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s:%d: duplicate key %q (previously defined on line %d)", path, lineNo, key, prevLine)
		}

		val, err := parseEnvValue(strings.TrimSpace(rawVal))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		seen[key] = lineNo
		values[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return values, nil
}

func parseEnvValue(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	switch raw[0] {
	case '\'':
		end := strings.IndexByte(raw[1:], '\'')
		if end == -1 {
			return "", errors.New("unterminated single-quoted value")
		}
		return raw[1 : 1+end], nil
	case '"':
		var b strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			ch := raw[i]
			if escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '\\', '"':
					b.WriteByte(ch)
				default:
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				return b.String(), nil
			}
			b.WriteByte(ch)
		}
		return "", errors.New("unterminated double-quoted value")
	default:
		// Strip inline comments preceded by whitespace.
		if idx := strings.Index(raw, " #"); idx != -1 {
			raw = raw[:idx]
		}
		if idx := strings.Index(raw, "\t#"); idx != -1 {
			raw = raw[:idx]
		}
		return strings.TrimSpace(raw), nil
	}
}
