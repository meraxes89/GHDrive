package logx

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"unicode"
)

const minScrubLen = 8

var redactedBytes = []byte("[REDACTED]")

// sensitiveQueryKeys are URL query parameter names whose values are always scrubbed.
var sensitiveQueryKeys = []string{
	"sig=",
	"token=",
	"access_token=",
	"X-Amz-Signature=",
	"X-Amz-Security-Token=",
}

// SanitizeDisplay escapes ASCII/C1 control runes and Unicode bidi override characters
// so untrusted vault filenames cannot inject ANSI escapes or spoof terminal display.
func SanitizeDisplay(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidiControl(r) || unicode.IsControl(r) {
			if r <= 0xff {
				fmt.Fprintf(&b, "\\x%02x", r)
			} else {
				fmt.Fprintf(&b, "\\u%04x", r)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isBidiControl(r rune) bool {
	return (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

// Scrubber redacts registered secrets (stored as wipeable [][]byte), Bearer tokens,
// and signed-URL query parameters on structured values BEFORE serialization.
type Scrubber struct {
	mu      sync.RWMutex
	secrets [][]byte
}

// Register stores a copy of secret (and its URL-escaped form if distinct) if len >= minScrubLen.
func (sc *Scrubber) Register(secret []byte) {
	if len(secret) < minScrubLen {
		return
	}
	raw := make([]byte, len(secret))
	copy(raw, secret)

	escaped := []byte(url.QueryEscape(string(raw)))
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.secrets = append(sc.secrets, raw)
	if !bytes.Equal(escaped, raw) && len(escaped) >= minScrubLen {
		sc.secrets = append(sc.secrets, escaped)
	}
}

// Close zeroes all stored secret byte buffers and clears the slice.
func (sc *Scrubber) Close() {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, buf := range sc.secrets {
		clear(buf)
	}
	sc.secrets = nil
}

// ScrubString redacts registered secrets, Bearer credentials, and sensitive URL query params.
func (sc *Scrubber) ScrubString(s string) string {
	if s == "" {
		return s
	}
	out := scrubBearer(s)
	out = scrubQueryParams(out)

	sc.mu.RLock()
	hasSecrets := len(sc.secrets) > 0
	if !hasSecrets {
		sc.mu.RUnlock()
		return out
	}
	var b []byte
	for _, sec := range sc.secrets {
		if len(sec) == 0 {
			continue
		}
		if b == nil {
			if !strings.Contains(out, string(sec)) {
				continue
			}
			b = []byte(out)
		}
		b = bytes.ReplaceAll(b, sec, redactedBytes)
	}
	sc.mu.RUnlock()
	if b != nil {
		return string(b)
	}
	return out
}

// scrubBearer replaces "Bearer <non-whitespace>" (case-insensitive) with "Bearer [REDACTED]".
func scrubBearer(s string) string {
	lower := strings.ToLower(s)
	if !strings.Contains(lower, "bearer ") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		idx := strings.Index(lower[i:], "bearer ")
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		start := i + idx
		b.WriteString(s[i : start+len("bearer ")])
		b.WriteString("[REDACTED]")
		j := start + len("bearer ")
		for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '\r' && s[j] != '\n' && s[j] != '"' && s[j] != '\'' && s[j] != ',' && s[j] != ')' {
			j++
		}
		i = j
	}
	return b.String()
}

// scrubQueryParams replaces values of known sensitive URL query keys with [REDACTED].
func scrubQueryParams(s string) string {
	if !strings.ContainsRune(s, '=') {
		return s
	}
	out := s
	for _, key := range sensitiveQueryKeys {
		lowerOut := strings.ToLower(out)
		lowerKey := strings.ToLower(key)
		if !strings.Contains(lowerOut, lowerKey) {
			continue
		}
		var b strings.Builder
		b.Grow(len(out))
		i := 0
		for i < len(out) {
			idx := strings.Index(lowerOut[i:], lowerKey)
			if idx < 0 {
				b.WriteString(out[i:])
				break
			}
			pos := i + idx
			// Ensure boundary: start of string or URL delimiter ('?', '&', ';', whitespace, quote).
			if pos > 0 {
				prev := out[pos-1]
				if prev != '?' && prev != '&' && prev != ';' && prev != ' ' && prev != '\t' && prev != '"' && prev != '\'' && prev != '(' {
					b.WriteString(out[i : pos+len(key)])
					i = pos + len(key)
					continue
				}
			}
			b.WriteString(out[i : pos+len(key)])
			b.WriteString("[REDACTED]")
			j := pos + len(key)
			for j < len(out) && out[j] != '&' && out[j] != ' ' && out[j] != '\t' && out[j] != '\r' && out[j] != '\n' && out[j] != '"' && out[j] != '\'' && out[j] != '#' {
				j++
			}
			i = j
		}
		out = b.String()
	}
	return out
}
