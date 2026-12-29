package netx

import (
	"bufio"
	"io"
	"net"
	"os"
	"strings"
)

const defaultTermuxPrefix = "/data/data/com.termux/files/usr"

// ParseNameservers extracts unique valid nameserver addresses formatted as
// host:53 (or [ipv6]:53) from resolv.conf-formatted input.
func ParseNameservers(r io.Reader) []string {
	var out []string
	seen := make(map[string]struct{})
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		// Strip inline comments.
		if idx := strings.IndexAny(line, "#;"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip := net.ParseIP(fields[1])
		if ip == nil {
			continue
		}
		addr := net.JoinHostPort(ip.String(), "53")
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

// TermuxPrefix returns $PREFIX if set, or the standard Termux prefix when it
// exists on disk.
func TermuxPrefix() string {
	if p := strings.TrimSpace(os.Getenv("PREFIX")); p != "" {
		return p
	}
	if fi, err := os.Stat(defaultTermuxPrefix); err == nil && fi.IsDir() {
		return defaultTermuxPrefix
	}
	return ""
}
