//go:build !android

package netx

import (
	"net"
	"net/http"
	"time"
)

// NewDialer returns a standard net.Dialer on non-Android platforms.
func NewDialer(timeout, keepAlive time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: keepAlive,
	}
}

// ConfigureTransport is a no-op on non-Android platforms.
func ConfigureTransport(_ *http.Transport) {}
