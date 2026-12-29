package cli

import (
	"errors"
	"net"
	"strings"

	"github.com/meraxes89/GHDrive/internal/storage"
)

// ErrSetupAborted is returned when the user cancels the interactive wizard
// with Esc or Ctrl+C before writing any configuration.
var ErrSetupAborted = errors.New("setup cancelled")

// ClassifyAccessError translates low-level network, DNS, TLS, and GitHub API
// failures into a clear headline and actionable fix hint for the user.
func ClassifyAccessError(err error) (headline, hint string) {
	if err == nil {
		return "", ""
	}
	msg := err.Error()
	low := strings.ToLower(msg)

	// Check DNS failures (including the classic Termux/Android [::1]:53 error).
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) || strings.Contains(low, "no such host") || strings.Contains(low, "[::1]:53") || strings.Contains(low, "127.0.0.1:53") {
		if strings.Contains(low, "[::1]:53") || strings.Contains(low, "127.0.0.1:53") {
			return "DNS lookup failed ([::1]:53 connection refused)",
				"Android/Termux has no /etc/resolv.conf. Update to the latest ghdrive build (which reads $PREFIX/etc/resolv.conf), or build natively inside Termux with `go build ./cmd/ghdrive`."
		}
		return "Could not resolve api.github.com (DNS error)",
			"Check your internet connection, VPN, or private DNS settings, then retry."
	}

	// TLS / certificate bundle issues.
	if strings.Contains(low, "x509:") || strings.Contains(low, "certificate") {
		return "TLS certificate verification failed",
			"Check your device date/time. On Termux, ensure SSL_CERT_FILE=$PREFIX/etc/tls/cert.pem is available."
	}

	// Generic timeout / connection errors.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "Connection to GitHub timed out",
			"Check your internet connection or proxy settings and retry."
	}
	if strings.Contains(low, "connection refused") || strings.Contains(low, "network is unreachable") || strings.Contains(low, "no route to host") {
		return "Could not connect to GitHub",
			"Check your internet connection, firewall, or proxy settings and retry."
	}

	// GitHub API status codes.
	var statusErr *storage.StatusError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case 401:
			return "GitHub rejected this token (401 Unauthorized)",
				"Make sure you pasted the full token (no extra spaces) and that it has not expired."
		case 403:
			return "Token lacks permission (403 Forbidden)",
				"In GitHub token settings, select this repository and set Contents = Read and write."
		case 404:
			return "Repository not found (404)",
				"Verify the owner/name spelling and make sure your fine-grained token includes this repository."
		}
	}
	if errors.Is(err, storage.ErrUnauthorized) || strings.Contains(low, "401") || strings.Contains(low, "bad credentials") {
		return "GitHub rejected this token (401 Unauthorized)",
			"Make sure you pasted the full token (no extra spaces) and that it has not expired."
	}
	if strings.Contains(low, "403") {
		return "Token lacks permission (403 Forbidden)",
			"In GitHub token settings, select this repository and set Contents = Read and write."
	}
	if errors.Is(err, storage.ErrNotFound) || strings.Contains(low, "404") {
		return "Repository not found (404)",
			"Verify the owner/name spelling and make sure your fine-grained token includes this repository."
	}

	return "Access check failed", msg
}
