package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/netx"
)

const (
	DefaultRepo      = "meraxes89/GHDrive"
	DefaultAPIBase   = "https://api.github.com"
	MaxChecksumBytes = 256 * 1024
	MaxArchiveBytes  = 100 * 1024 * 1024
	MaxBinaryBytes   = 100 * 1024 * 1024
	MaxJSONBytes     = 2 * 1024 * 1024
)

var (
	ErrUnsupportedPlatform = errors.New("update: unsupported platform")
	ErrChecksumMismatch    = errors.New("update: SHA-256 checksum mismatch")
	ErrUnsafeArchive       = errors.New("update: unsafe archive")
	ErrDowngradeBlocked    = errors.New("update: downgrade refused without --allow-downgrade")
	ErrDevBuildBlocked     = errors.New("update: dev build refused without --force")
	ErrSelfTestFailed      = errors.New("update: new binary self-test failed")
	ErrRedirectBlocked     = errors.New("update: redirect to disallowed host or scheme")
)

var allowedHosts = map[string]struct{}{
	"api.github.com":                        {},
	"github.com":                            {},
	"objects.githubusercontent.com":         {},
	"release-assets.githubusercontent.com":  {},
	"github-releases.githubusercontent.com": {},
}

// Options configures a Run update check or installation.
type Options struct {
	Repo           string // Default DefaultRepo
	CurrentVersion string
	TargetVersion  string // "" = /releases/latest
	GOOS, GOARCH   string // Supported: linux/{amd64,arm64}, windows/amd64, android/arm64
	APIBase        string // Default DefaultAPIBase (httptest injectable)
	ExePath        string // Optional override for tests; defaults to os.Executable()
	AllowDowngrade bool
	ForceDev       bool
	CheckOnly      bool
	SkipSelfTest   bool
	Client         *http.Client // Optional test client
}

// Result summarizes an update check or completed installation.
type Result struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	AssetName      string `json:"asset_name,omitempty"`
	UpdateAvail    bool   `json:"update_available"`
	Installed      bool   `json:"installed"`
	ExePath        string `json:"exe_path,omitempty"`
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// SupportedPlatform reports whether goos/goarch is a supported GHDrive target (no darwin).
func SupportedPlatform(goos, goarch string) bool {
	switch goos {
	case "linux":
		return goarch == "amd64" || goarch == "arm64"
	case "windows":
		return goarch == "amd64"
	case "android":
		return goarch == "arm64"
	default:
		return false
	}
}

// ExpectedAssetName returns the canonical release asset name for version/goos/goarch.
func ExpectedAssetName(tag, goos, goarch string) (assetName, binName string, err error) {
	if !SupportedPlatform(goos, goarch) {
		return "", "", fmt.Errorf("%w: %s/%s", ErrUnsupportedPlatform, goos, goarch)
	}
	ver := strings.TrimPrefix(tag, "v")
	ext := ".tar.gz"
	binName = "ghdrive"
	if goos == "windows" {
		ext = ".zip"
		binName = "ghdrive.exe"
	}
	return fmt.Sprintf("ghdrive_%s_%s_%s%s", ver, goos, goarch, ext), binName, nil
}

// Run checks for (and unless CheckOnly, installs) a verified GHDrive release.
func Run(ctx context.Context, opts Options) (Result, error) {
	res := Result{CurrentVersion: opts.CurrentVersion}
	if !SupportedPlatform(opts.GOOS, opts.GOARCH) {
		return res, fmt.Errorf("%w: %s/%s", ErrUnsupportedPlatform, opts.GOOS, opts.GOARCH)
	}
	repo := opts.Repo
	if repo == "" {
		repo = DefaultRepo
	}
	apiBase := strings.TrimRight(opts.APIBase, "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}

	isCustomAPIBase := apiBase != DefaultAPIBase
	client := opts.Client
	if client == nil {
		client = newSafeClient(isCustomAPIBase, apiBase)
	}

	// Refuse updating a dev build unless --force (or --check).
	if !opts.CheckOnly && isDevVersion(opts.CurrentVersion) && !opts.ForceDev {
		return res, ErrDevBuildBlocked
	}

	// Resolve real executable path and probe write access BEFORE downloading.
	exePath := opts.ExePath
	if exePath == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil {
			return res, err
		}
	}
	realExe, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		if opts.CheckOnly {
			realExe = exePath
		} else {
			return res, fmt.Errorf("update: resolve executable symlink: %w", err)
		}
	}
	res.ExePath = realExe
	if !opts.CheckOnly {
		if err := probeDirWritable(filepath.Dir(realExe)); err != nil {
			return res, fmt.Errorf("update: executable directory not writable: %w", err)
		}
	}

	// Fetch release metadata (never attaches GHDRIVE_TOKEN).
	relURL := apiBase + "/repos/" + repo + "/releases/latest"
	if opts.TargetVersion != "" {
		tag := opts.TargetVersion
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
		relURL = apiBase + "/repos/" + repo + "/releases/tags/" + url.PathEscape(tag)
	}
	relBody, err := httpGetLimited(ctx, client, relURL, MaxJSONBytes)
	if err != nil {
		return res, fmt.Errorf("update: fetch release metadata: %w", err)
	}
	var rel ghRelease
	if err := json.Unmarshal(relBody, &rel); err != nil {
		return res, fmt.Errorf("update: decode release metadata: %w", err)
	}
	if rel.TagName == "" {
		return res, errors.New("update: release missing tag_name")
	}
	res.LatestVersion = rel.TagName

	cmp, cmpOK := CompareSemVer(opts.CurrentVersion, rel.TagName)
	if cmpOK {
		if cmp == 0 && opts.TargetVersion == "" {
			return res, nil
		}
		if cmp > 0 {
			if opts.TargetVersion == "" || !opts.AllowDowngrade {
				if opts.CheckOnly {
					return res, nil
				}
				return res, fmt.Errorf("%w: current=%s target=%s", ErrDowngradeBlocked, opts.CurrentVersion, rel.TagName)
			}
		}
		res.UpdateAvail = cmp < 0 || (cmp > 0 && opts.AllowDowngrade)
	} else {
		// dev build with --force or --check
		res.UpdateAvail = true
	}

	assetName, binName, err := ExpectedAssetName(rel.TagName, opts.GOOS, opts.GOARCH)
	if err != nil {
		return res, err
	}
	res.AssetName = assetName

	if opts.CheckOnly {
		return res, nil
	}

	var assetURL, sumURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			assetURL = a.BrowserDownloadURL
		case "SHA256SUMS.txt":
			sumURL = a.BrowserDownloadURL
		}
	}
	if assetURL == "" {
		return res, fmt.Errorf("update: release %s missing asset %q", rel.TagName, assetName)
	}
	if sumURL == "" {
		return res, fmt.Errorf("%w: release %s missing SHA256SUMS.txt", ErrChecksumMismatch, rel.TagName)
	}

	// Validate initial URLs against host allowlist too.
	if err := validateURL(sumURL, isCustomAPIBase, apiBase); err != nil {
		return res, err
	}
	if err := validateURL(assetURL, isCustomAPIBase, apiBase); err != nil {
		return res, err
	}

	// Download and parse SHA256SUMS.txt.
	sumBytes, err := httpGetLimited(ctx, client, sumURL, MaxChecksumBytes)
	if err != nil {
		return res, fmt.Errorf("update: download SHA256SUMS.txt: %w", err)
	}
	wantHash, err := lookupChecksum(sumBytes, assetName)
	if err != nil {
		return res, err
	}

	// Download asset into same directory as realExe so os.Rename stays same-filesystem.
	dir := filepath.Dir(realExe)
	ext := ".tar.gz"
	if strings.HasSuffix(strings.ToLower(assetName), ".zip") {
		ext = ".zip"
	}
	archTmp, err := os.CreateTemp(dir, ".ghdrive-archive-*"+ext)
	if err != nil {
		return res, err
	}
	archPath := archTmp.Name()
	defer os.Remove(archPath)

	gotHash, err := downloadAndHash(ctx, client, assetURL, archTmp, MaxArchiveBytes)
	_ = archTmp.Close()
	if err != nil {
		return res, fmt.Errorf("update: download asset: %w", err)
	}
	if !strings.EqualFold(gotHash, wantHash) {
		return res, fmt.Errorf("%w: got=%s want=%s", ErrChecksumMismatch, gotHash, wantHash)
	}

	// Extract verified binary.
	stagedBin, err := extractBinary(archPath, dir, binName)
	if err != nil {
		return res, err
	}
	defer os.Remove(stagedBin)

	// Execute self-test before atomic swap.
	if !opts.SkipSelfTest {
		if err := runSelfTest(ctx, stagedBin, rel.TagName); err != nil {
			return res, err
		}
	}

	// Atomic swap (with Windows rollback).
	if err := atomicSwapBinary(stagedBin, realExe); err != nil {
		return res, err
	}
	res.Installed = true
	return res, nil
}

func runSelfTest(ctx context.Context, stagedBin, wantTag string) error {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, stagedBin, "version", "--json")
	cmd.Env = []string{} // minimal env
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSelfTestFailed, err)
	}
	var payload struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return fmt.Errorf("%w: invalid version JSON: %v", ErrSelfTestFailed, err)
	}
	wantVer := strings.TrimPrefix(wantTag, "v")
	gotVer := strings.TrimPrefix(payload.Version, "v")
	if payload.Version != "" && gotVer != wantVer {
		return fmt.Errorf("%w: version mismatch got=%s want=%s", ErrSelfTestFailed, gotVer, wantVer)
	}
	return nil
}

func newSafeClient(allowCustom bool, apiBase string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	netx.ConfigureTransport(tr)
	return &http.Client{
		Transport: tr,
		Timeout:   2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("%w: too many redirects", ErrRedirectBlocked)
			}
			return validateURL(req.URL.String(), allowCustom, apiBase)
		},
	}
}

func validateURL(raw string, allowCustom bool, apiBase string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid URL %q", ErrRedirectBlocked, raw)
	}
	if allowCustom {
		if baseU, berr := url.Parse(apiBase); berr == nil && u.Host == baseU.Host && (u.Scheme == "http" || u.Scheme == "https") {
			return nil
		}
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%w: non-HTTPS scheme %q", ErrRedirectBlocked, u.Scheme)
	}
	if _, ok := allowedHosts[strings.ToLower(u.Hostname())]; !ok {
		return fmt.Errorf("%w: disallowed host %q", ErrRedirectBlocked, u.Hostname())
	}
	return nil
}

func httpGetLimited(ctx context.Context, client *http.Client, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "GHDrive-SelfUpdate")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte limit", limit)
	}
	return data, nil
}

func downloadAndHash(ctx context.Context, client *http.Client, rawURL string, dst io.Writer, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "GHDrive-SelfUpdate")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", fmt.Errorf("asset exceeds %d byte limit", limit)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func probeDirWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".ghdrive-write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func isDevVersion(v string) bool {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	return v == "" || v == "dev" || strings.HasPrefix(v, "0.0.0")
}

// CompareSemVer compares two vX.Y.Z strings. Returns (-1,true), (0,true), (1,true),
// or (0,false) if either string is not valid SemVer.
func CompareSemVer(a, b string) (int, bool) {
	pa, okA := parseSemVer(a)
	pb, okB := parseSemVer(b)
	if !okA || !okB {
		return 0, false
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1, true
		}
		if pa[i] > pb[i] {
			return 1, true
		}
	}
	return 0, true
}

func parseSemVer(s string) ([3]int, bool) {
	var out [3]int
	s = strings.TrimSpace(strings.TrimPrefix(s, "v"))
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
