package serve

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
)

// BuildHostAllowlist returns the normalized set of allowed Host header hostnames
// for loopback-safe DNS-rebinding protection.
func BuildHostAllowlist(addr string, extra []string) map[string]struct{} {
	return buildHostAllowlist(addr, extra)
}

// CheckHostAllowed verifies that the request's Host header hostname is present
// in the allowlist.
func CheckHostAllowed(reqHost string, allowed map[string]struct{}) bool {
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))
	_, ok := allowed[reqHost]
	return ok
}

// ConstantTimeBasicAuth validates HTTP Basic Auth credentials against
// pre-hashed SHA-256 digests in constant time.
func ConstantTimeBasicAuth(r *http.Request, userSum, passSum [32]byte) bool {
	u, p, ok := r.BasicAuth()
	uSum := sha256.Sum256([]byte(u))
	pSum := sha256.Sum256([]byte(p))
	uMatch := subtle.ConstantTimeCompare(uSum[:], userSum[:]) == 1
	pMatch := subtle.ConstantTimeCompare(pSum[:], passSum[:]) == 1
	return ok && uMatch && pMatch
}

// ApplySecurityHeaders applies baseline hardening headers for HTML/API responses.
func ApplySecurityHeaders(w http.ResponseWriter, csp string) {
	if csp != "" {
		w.Header().Set("Content-Security-Policy", csp)
	}
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// ServeRemoteFile streams a decrypted vault file with Range support, ETag,
// FrameCache reuse, and XSS sandbox protections for active web types.
func ServeRemoteFile(w http.ResponseWriter, r *http.Request, eng *engine.Engine, cache *engine.FrameCache, logical string, ent manifest.FileEntry) {
	rf, err := eng.OpenFile(r.Context(), logical, cache)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to open file", http.StatusInternalServerError)
		return
	}
	defer rf.Close()

	base := path.Base(logical)
	ct := mime.TypeByExtension(strings.ToLower(path.Ext(base)))
	if ct == "" {
		ct = "application/octet-stream"
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, hex.EncodeToString(ent.ContentHash[:])))
	w.Header().Set("Accept-Ranges", "bytes")

	if isDangerousWebType(ct) {
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeDispositionName(base)))
	}

	http.ServeContent(w, r, base, rf.ModTime(), rf)
}
