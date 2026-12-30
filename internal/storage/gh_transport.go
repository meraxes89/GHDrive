package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/netx"
)

// ghTransport isolates GitHub Control Plane / Data Plane HTTP clients,
// AIMD rate-limit pacing, ETag caching, retry loops, and origin/redirect
// security checks from Releases domain logic.
type ghTransport struct {
	token      config.Secret
	apiBase    string
	uploadBase string
	apiOrigin  string // scheme://host

	apiClient    *http.Client
	uploadClient *http.Client // Multi-TCP HTTP/1.1 client for bulk asset PUTs
	cdnClient    *http.Client // Data plane: zero access to config.Secret
	pacer        *pacer

	etagMu    sync.Mutex
	etagPages map[string]etagPageEntry
	etagHits  atomic.Int64

	maxRetries       int
	apiTimeout       time.Duration
	idleTimeout      time.Duration
	allowInsecureCDN bool

	apiCalls    atomic.Int64
	cdnRequests atomic.Int64
	retries     atomic.Int64
}

func newGHTransport(cfg config.Config, apiBase, uploadBase string, apiURL *url.URL, opts GitHubOptions, clk clock) *ghTransport {
	maxConn := cfg.Transfers * 2
	if maxConn < 16 {
		maxConn = 16
	}
	newAPITransport := func() *http.Transport {
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           netx.NewDialer(15*time.Second, 30*time.Second).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          maxConn * 2,
			MaxIdleConnsPerHost:   maxConn,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
		netx.ConfigureTransport(tr)
		return tr
	}
	// Bulk data transport disables HTTP/2 multiplexing so each concurrent worker
	// gets its own TCP congestion window on lossy Wi-Fi/mobile networks.
	newBulkTransport := func() *http.Transport {
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           netx.NewDialer(15*time.Second, 30*time.Second).DialContext,
			ForceAttemptHTTP2:     false,
			TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
			MaxIdleConns:          maxConn * 2,
			MaxIdleConnsPerHost:   maxConn,
			WriteBufferSize:       bulkSocketBufBytes,
			ReadBufferSize:        bulkSocketBufBytes,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}
		netx.ConfigureTransport(tr)
		return tr
	}

	// Control plane never follows redirects automatically (prevents token leakage).
	apiClient := &http.Client{
		Transport: newAPITransport(),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// Bulk upload plane also blocks redirects while using dedicated multi-TCP HTTP/1.1.
	uploadClient := &http.Client{
		Transport: newBulkTransport(),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// Data plane has zero access to config.Secret and no blanket Client.Timeout.
	cdnClient := &http.Client{
		Transport: newBulkTransport(),
	}

	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}
	apiTimeout := opts.APITimeout
	if apiTimeout <= 0 {
		apiTimeout = defaultAPITimeout
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
	}

	p := newPacer(clk)
	if opts.TPSLimit > 0 {
		p.setTPSLimit(opts.TPSLimit, opts.TPSLimitBurst)
	}

	return &ghTransport{
		token:            cfg.Token,
		apiBase:          apiBase,
		uploadBase:       uploadBase,
		apiOrigin:        strings.ToLower(apiURL.Scheme) + "://" + strings.ToLower(apiURL.Host),
		apiClient:        apiClient,
		uploadClient:     uploadClient,
		cdnClient:        cdnClient,
		pacer:            p,
		etagPages:        make(map[string]etagPageEntry),
		maxRetries:       maxRetries,
		apiTimeout:       apiTimeout,
		idleTimeout:      idleTimeout,
		allowInsecureCDN: opts.AllowInsecureCDN || cfg.AllowInsecureHTTP,
	}
}

func (t *ghTransport) close() {
	t.apiClient.CloseIdleConnections()
	t.uploadClient.CloseIdleConnections()
	t.cdnClient.CloseIdleConnections()
}

func (t *ghTransport) getETagPage(pageURL string) (etagPageEntry, bool) {
	t.etagMu.Lock()
	defer t.etagMu.Unlock()
	cached, ok := t.etagPages[pageURL]
	return cached, ok
}

func (t *ghTransport) putETagPage(pageURL string, entry etagPageEntry) {
	t.etagMu.Lock()
	defer t.etagMu.Unlock()
	if len(t.etagPages) >= maxETagCacheEntries {
		clear(t.etagPages)
	}
	t.etagPages[pageURL] = entry
}

func (t *ghTransport) doAPI(
	ctx context.Context,
	l lane,
	method, endpoint string,
	payload []byte,
	accept string,
) (*http.Response, []byte, error) {
	return t.doAPIWithHeaders(ctx, l, method, endpoint, payload, accept, nil)
}

func (t *ghTransport) doAPIWithHeaders(
	ctx context.Context,
	l lane,
	method, endpoint string,
	payload []byte,
	accept string,
	extraHeaders map[string]string,
) (*http.Response, []byte, error) {
	var lastErr error
	for attempt := 0; attempt <= t.maxRetries; attempt++ {
		if attempt > 0 {
			t.retries.Add(1)
		}
		reqCtx, cancel := context.WithTimeout(ctx, t.apiTimeout)
		isCanary, err := t.pacer.Acquire(reqCtx, l)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, endpoint, bodyReader)
		if err != nil {
			if isCanary {
				t.pacer.ReleaseCanary()
			}
			cancel()
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+t.token.Expose())
		req.Header.Set("Accept", accept)
		req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
		for hk, hv := range extraHeaders {
			req.Header.Set(hk, hv)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		t.apiCalls.Add(1)
		resp, err := t.apiClient.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			wait := t.pacer.OnError(isCanary)
			if attempt == t.maxRetries || ctx.Err() != nil {
				return nil, nil, err
			}
			if serr := t.pacer.clock.Sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}

		t.pacer.ObserveHeaders(resp.Header)
		var (
			body    []byte
			readErr error
		)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			body, readErr = io.ReadAll(io.LimitReader(resp.Body, MaxAPIBodyBytes+1))
			if readErr == nil && int64(len(body)) > MaxAPIBodyBytes {
				readErr = fmt.Errorf("API response body exceeded %d byte limit", MaxAPIBodyBytes)
			}
		} else {
			body, _ = io.ReadAll(io.LimitReader(resp.Body, MaxErrorBodyBytes))
		}
		drainAndClose(resp.Body)
		cancel()
		if readErr != nil {
			lastErr = readErr
			wait := t.pacer.OnError(isCanary)
			if attempt == t.maxRetries || ctx.Err() != nil {
				return nil, nil, readErr
			}
			if serr := t.pacer.clock.Sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}

		msg := extractGHMessage(body)
		if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
			ra := parseRetryAfter(resp.Header, t.pacer.clock.Now())
			t.pacer.OnThrottle(isCanary, ra)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg, Err: ErrRateLimited}
			if attempt == t.maxRetries {
				return nil, nil, lastErr
			}
			continue
		}
		if resp.StatusCode >= 500 && resp.StatusCode < 600 {
			wait := t.pacer.OnError(isCanary)
			lastErr = &StatusError{StatusCode: resp.StatusCode, Message: msg}
			if attempt == t.maxRetries {
				return nil, nil, lastErr
			}
			if serr := t.pacer.clock.Sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}

		t.pacer.OnSuccess(isCanary)
		return resp, body, nil
	}
	return nil, nil, lastErr
}

func (t *ghTransport) validateSameAPIOrigin(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%w: invalid pagination URL %q", ErrInvalidInput, rawURL)
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	if origin != t.apiOrigin {
		return fmt.Errorf("%w: refusing cross-origin pagination URL %q (expected %s)", ErrUnauthorized, rawURL, t.apiOrigin)
	}
	return nil
}

func (t *ghTransport) validateCDNURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%w: invalid CDN redirect URL %q", ErrInvalidInput, rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if scheme == "http" && (t.allowInsecureCDN || host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return nil
	}
	return fmt.Errorf("%w: insecure CDN redirect URL %q", ErrUnauthorized, rawURL)
}

func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, drainErrorLimitByte))
	_ = rc.Close()
}

func parseNextLink(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		if start := strings.IndexByte(part, '<'); start != -1 {
			if end := strings.IndexByte(part[start+1:], '>'); end != -1 {
				return part[start+1 : start+1+end]
			}
		}
	}
	return ""
}

func parseContentRange(header string) (start, end, total int64, err error) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes ") {
		return 0, 0, -1, fmt.Errorf("missing 'bytes ' prefix in Content-Range %q", header)
	}
	spec := strings.TrimPrefix(header, "bytes ")
	rangePart, totalPart, ok := strings.Cut(spec, "/")
	if !ok {
		return 0, 0, -1, fmt.Errorf("malformed Content-Range %q", header)
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, 0, -1, fmt.Errorf("malformed Content-Range span %q", header)
	}
	start, err = strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		return 0, 0, -1, fmt.Errorf("bad Content-Range start %q", header)
	}
	end, err = strconv.ParseInt(endStr, 10, 64)
	if err != nil {
		return 0, 0, -1, fmt.Errorf("bad Content-Range end %q", header)
	}
	if totalPart == "*" {
		total = -1
	} else {
		total, err = strconv.ParseInt(totalPart, 10, 64)
		if err != nil {
			return 0, 0, -1, fmt.Errorf("bad Content-Range total %q", header)
		}
	}
	return start, end, total, nil
}

func extractGHMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &e); err == nil && e.Message != "" {
		return e.Message
	}
	return strings.TrimSpace(string(body))
}

func mapHTTPStatus(statusCode int, body []byte) error {
	msg := extractGHMessage(body)
	switch statusCode {
	case http.StatusNotFound:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrNotFound}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrUnauthorized}
	case http.StatusRequestedRangeNotSatisfiable:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrRangeNotSatisfiable}
	case http.StatusTooManyRequests:
		return &StatusError{StatusCode: statusCode, Message: msg, Err: ErrRateLimited}
	default:
		return &StatusError{StatusCode: statusCode, Message: msg}
	}
}
