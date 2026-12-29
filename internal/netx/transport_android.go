//go:build android

package netx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

var (
	fallbackDNS = []string{"1.1.1.1:53", "8.8.8.8:53", "8.8.4.4:53"}

	initOnce    sync.Once
	androidRes  *net.Resolver
	androidPool *x509.CertPool
)

func loadAndroidNetConfig() {
	// If standard /etc/resolv.conf is missing (the case on Android/Termux when
	// built with CGO_ENABLED=0), point Go's pure-Go resolver at Termux's
	// resolv.conf, falling back to public DNS instead of [::1]:53.
	if _, err := os.Stat("/etc/resolv.conf"); err != nil {
		servers := readTermuxNameservers()
		if len(servers) == 0 {
			servers = fallbackDNS
		}
		var idx atomic.Uint64
		androidRes = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				d := net.Dialer{Timeout: 5 * time.Second}
				start := idx.Add(1) - 1
				var lastErr error
				for i := range servers {
					addr := servers[(int(start)+i)%len(servers)]
					conn, dialErr := d.DialContext(ctx, network, addr)
					if dialErr == nil {
						return conn, nil
					}
					lastErr = dialErr
				}
				return nil, lastErr
			},
		}
	}

	// Ensure Termux's CA bundle is available when system certs are missing.
	if envCert := os.Getenv("SSL_CERT_FILE"); envCert == "" {
		if prefix := TermuxPrefix(); prefix != "" {
			certPath := filepath.Join(prefix, "etc", "tls", "cert.pem")
			if pem, err := os.ReadFile(certPath); err == nil && len(pem) > 0 {
				pool, _ := x509.SystemCertPool()
				if pool == nil {
					pool = x509.NewCertPool()
				}
				if pool.AppendCertsFromPEM(pem) {
					androidPool = pool
				}
			}
		}
	}
}

func readTermuxNameservers() []string {
	var candidates []string
	if prefix := TermuxPrefix(); prefix != "" {
		candidates = append(candidates, filepath.Join(prefix, "etc", "resolv.conf"))
	}
	candidates = append(candidates, filepath.Join(defaultTermuxPrefix, "etc", "resolv.conf"))
	for _, path := range candidates {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		servers := ParseNameservers(f)
		_ = f.Close()
		if len(servers) > 0 {
			return servers
		}
	}
	return nil
}

// NewDialer returns a net.Dialer configured with Android/Termux DNS resolution
// when /etc/resolv.conf is absent.
func NewDialer(timeout, keepAlive time.Duration) *net.Dialer {
	initOnce.Do(loadAndroidNetConfig)
	d := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: keepAlive,
	}
	if androidRes != nil {
		d.Resolver = androidRes
	}
	return d
}

// ConfigureTransport attaches Termux CA roots and Android DNS resolution to tr.
func ConfigureTransport(tr *http.Transport) {
	if tr == nil {
		return
	}
	initOnce.Do(loadAndroidNetConfig)
	if tr.DialContext == nil {
		tr.DialContext = NewDialer(15*time.Second, 30*time.Second).DialContext
	}
	if androidPool != nil {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		if tr.TLSClientConfig.RootCAs == nil {
			tr.TLSClientConfig.RootCAs = androidPool
		}
	}
}
