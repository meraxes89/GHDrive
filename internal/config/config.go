package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	DefaultEnvFile          = ".env.local"
	DefaultTransfers        = 4
	DefaultFrameSize        = 4 * 1024 * 1024  // 4 MiB (matches S2 AEAD frame size)
	DefaultChunkSize        = 64 * 1024 * 1024 // 64 MiB
	DefaultVolumeMaxAssets  = 950              // Headroom under GitHub's 1,000-asset release cap
	DefaultGitHubAPIBase    = "https://api.github.com"
	DefaultGitHubUploadBase = "https://uploads.github.com"

	minChunkSize      = DefaultFrameSize   // 4 MiB
	maxChunkSize      = 1024 * 1024 * 1024 // 1 GiB
	maxTransfers      = 64
	maxVolumeAssetCap = 999
)

var (
	repoPartRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	deviceIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{3,31}$`)
)

// Config is a validated value snapshot of GHDrive runtime configuration and
// local device identity. Load returns Config by value so callers cannot mutate
// another subsystem's configuration.
type Config struct {
	Repo     string `json:"repo"`
	Owner    string `json:"owner"`
	RepoName string `json:"repo_name"`

	Token Secret `json:"-"`
	Key   Secret `json:"-"`

	DeviceID        string `json:"device_id"`
	StateDir        string `json:"state_dir"`
	CacheDir        string `json:"cache_dir"`
	LocalStore      string `json:"local_store,omitempty"`
	SourceEnvFile   string `json:"source_env_file,omitempty"`
	Transfers       int    `json:"transfers"`
	ChunkSize       int64  `json:"chunk_size"`
	VolumeMaxAssets int    `json:"volume_max_assets"`

	GitHubAPIBase     string `json:"github_api_base"`
	GitHubUploadBase  string `json:"github_upload_base"`
	AllowInsecureHTTP bool   `json:"-"`
}

// RepoStateDir returns the durable per-repository state directory
// (<StateDir>/repos/<owner>__<repo>), used by S5 (SQLite index) and S6.
func (c Config) RepoStateDir() string {
	return filepath.Join(c.StateDir, "repos", c.Owner+"__"+c.RepoName)
}

// RepoCacheDir returns the ephemeral per-repository cache directory
// (<CacheDir>/repos/<owner>__<repo>), used by S7 (staged uploads/frame cache).
func (c Config) RepoCacheDir() string {
	return filepath.Join(c.CacheDir, "repos", c.Owner+"__"+c.RepoName)
}

// LoadOptions configures how Config is loaded.
type LoadOptions struct {
	// EnvFile overrides DefaultEnvFile. If empty, DefaultEnvFile is used and
	// silently skipped when missing. If non-empty and missing, Load returns ErrEnvFileNotFound.
	EnvFile string

	// Explicit overrides take highest precedence (above process env and EnvFile).
	Repo             string
	Token            string
	Key              string
	DeviceID         string
	StateDir         string
	CacheDir         string
	LocalStore       string
	Transfers        int
	ChunkSize        int64
	VolumeMaxAssets  int
	GitHubAPIBase    string
	GitHubUploadBase string

	// AllowInsecureHTTP allows http:// for non-loopback GitHub API/upload bases
	// (intended for dev/tests or private mocks only).
	AllowInsecureHTTP bool

	// DisableDeviceIDWrite prevents persisting a newly generated device ID to StateDir.
	DisableDeviceIDWrite bool

	// StrictFilePerms causes group/world-readable env or secret files (mode & 0o077 != 0)
	// to fail with ErrInsecurePermissions on Unix instead of emitting a warning.
	StrictFilePerms bool

	// WarnFunc receives non-fatal configuration warnings (e.g. loose file permissions).
	WarnFunc func(string)
}

// Load resolves configuration with precedence:
// explicit LoadOptions > process environment > EnvFile (.env.local) > defaults.
func Load(opts LoadOptions) (Config, error) {
	fileVars := map[string]string{}
	envPath := opts.EnvFile
	explicitEnv := envPath != ""
	var sourceEnvFile string
	if envPath == "" {
		if _, statErr := os.Stat(DefaultEnvFile); statErr == nil {
			envPath = DefaultEnvFile
		} else if defCfg, dErr := DefaultConfigFilePath(); dErr == nil {
			if _, statErr := os.Stat(defCfg); statErr == nil {
				envPath = defCfg
			}
		}
	}

	if envPath != "" {
		parsed, err := ParseDotEnvWithOptions(envPath, opts.StrictFilePerms, opts.WarnFunc)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if explicitEnv {
					return Config{}, fmt.Errorf("%w: %q", ErrEnvFileNotFound, envPath)
				}
			} else {
				return Config{}, fmt.Errorf("load env file %q: %w", envPath, err)
			}
		} else {
			fileVars = parsed
			sourceEnvFile = envPath
		}
	}

	lookup := func(name string) string {
		if v, ok := os.LookupEnv(name); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(fileVars[name])
	}

	token, err := resolveSecret(
		opts.Token,
		"GHDRIVE_TOKEN", "GHDRIVE_TOKEN_FILE",
		fileVars, opts.StrictFilePerms, opts.WarnFunc,
		true,
	)
	if err != nil {
		return Config{}, err
	}

	key, err := resolveSecret(
		opts.Key,
		"GHDRIVE_KEY", "GHDRIVE_KEY_FILE",
		fileVars, opts.StrictFilePerms, opts.WarnFunc,
		false,
	)
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		Repo:              firstNonEmpty(opts.Repo, lookup("GHDRIVE_REPO")),
		Token:             token,
		Key:               key,
		DeviceID:          firstNonEmpty(opts.DeviceID, lookup("GHDRIVE_DEVICE_ID")),
		StateDir:          firstNonEmpty(opts.StateDir, lookup("GHDRIVE_STATE_DIR")),
		CacheDir:          firstNonEmpty(opts.CacheDir, lookup("GHDRIVE_CACHE_DIR")),
		LocalStore:        firstNonEmpty(opts.LocalStore, lookup("GHDRIVE_LOCAL_STORE")),
		SourceEnvFile:     sourceEnvFile,
		Transfers:         DefaultTransfers,
		ChunkSize:         DefaultChunkSize,
		VolumeMaxAssets:   DefaultVolumeMaxAssets,
		GitHubAPIBase:     strings.TrimRight(firstNonEmpty(opts.GitHubAPIBase, lookup("GHDRIVE_API_BASE"), DefaultGitHubAPIBase), "/"),
		GitHubUploadBase:  strings.TrimRight(firstNonEmpty(opts.GitHubUploadBase, lookup("GHDRIVE_UPLOAD_BASE"), DefaultGitHubUploadBase), "/"),
		AllowInsecureHTTP: opts.AllowInsecureHTTP,
	}

	if opts.Transfers != 0 {
		cfg.Transfers = opts.Transfers
	} else if raw := lookup("GHDRIVE_TRANSFERS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid GHDRIVE_TRANSFERS %q: %v", ErrInvalidRange, raw, err)
		}
		cfg.Transfers = n
	}

	if opts.ChunkSize != 0 {
		cfg.ChunkSize = opts.ChunkSize
	} else if raw := lookup("GHDRIVE_CHUNK_SIZE"); raw != "" {
		n, err := ParseSize(raw)
		if err != nil {
			return Config{}, fmt.Errorf("GHDRIVE_CHUNK_SIZE: %w", err)
		}
		cfg.ChunkSize = n
	}

	if opts.VolumeMaxAssets != 0 {
		cfg.VolumeMaxAssets = opts.VolumeMaxAssets
	} else if raw := lookup("GHDRIVE_VOLUME_MAX_ASSETS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid GHDRIVE_VOLUME_MAX_ASSETS %q: %v", ErrInvalidRange, raw, err)
		}
		cfg.VolumeMaxAssets = n
	}

	if cfg.StateDir == "" {
		dir, err := defaultStateDir()
		if err != nil {
			return Config{}, fmt.Errorf("resolve state dir: %w", err)
		}
		cfg.StateDir = dir
	} else {
		cfg.StateDir, err = cleanExpandedDir(cfg.StateDir)
		if err != nil {
			return Config{}, fmt.Errorf("expand state dir: %w", err)
		}
	}

	if cfg.CacheDir == "" {
		dir, err := defaultCacheDir()
		if err != nil {
			return Config{}, fmt.Errorf("resolve cache dir: %w", err)
		}
		cfg.CacheDir = dir
	} else {
		cfg.CacheDir, err = cleanExpandedDir(cfg.CacheDir)
		if err != nil {
			return Config{}, fmt.Errorf("expand cache dir: %w", err)
		}
	}

	owner, name, err := parseRepo(cfg.Repo)
	if err != nil {
		return Config{}, err
	}
	cfg.Owner = owner
	cfg.RepoName = name

	if cfg.DeviceID == "" {
		id, err := loadOrCreateDeviceID(cfg.StateDir, !opts.DisableDeviceIDWrite)
		if err != nil {
			return Config{}, err
		}
		cfg.DeviceID = id
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks all configuration invariants.
func (c Config) Validate() error {
	if c.Owner == "" || c.RepoName == "" {
		return fmt.Errorf("%w: GHDRIVE_REPO must be set in owner/repo format", ErrMissingRequired)
	}
	tokenVal := c.Token.Expose()
	if strings.TrimSpace(tokenVal) == "" {
		return fmt.Errorf("%w: GHDRIVE_TOKEN or GHDRIVE_TOKEN_FILE is required", ErrMissingRequired)
	}
	if strings.ContainsAny(tokenVal, "\r\n") {
		return fmt.Errorf("%w: GHDRIVE_TOKEN must not contain newlines", ErrMissingRequired)
	}
	if strings.TrimSpace(c.Key.Expose()) == "" {
		return fmt.Errorf("%w: GHDRIVE_KEY or GHDRIVE_KEY_FILE is required", ErrMissingRequired)
	}
	if !deviceIDRe.MatchString(c.DeviceID) {
		return fmt.Errorf("%w: %q (must match %s)", ErrInvalidDeviceID, c.DeviceID, deviceIDRe.String())
	}
	if c.Transfers < 1 || c.Transfers > maxTransfers {
		return fmt.Errorf("%w: transfers must be between 1 and %d (got %d)", ErrInvalidRange, maxTransfers, c.Transfers)
	}
	if c.ChunkSize < minChunkSize || c.ChunkSize > maxChunkSize {
		return fmt.Errorf("%w: chunk size must be between %d and %d bytes (got %d)", ErrInvalidRange, minChunkSize, maxChunkSize, c.ChunkSize)
	}
	if c.ChunkSize%DefaultFrameSize != 0 {
		return fmt.Errorf("%w: chunk size (%d) must be a multiple of frame size (%d)", ErrInvalidSize, c.ChunkSize, DefaultFrameSize)
	}
	if c.VolumeMaxAssets < 1 || c.VolumeMaxAssets > maxVolumeAssetCap {
		return fmt.Errorf("%w: volume max assets must be between 1 and %d (got %d)", ErrInvalidRange, maxVolumeAssetCap, c.VolumeMaxAssets)
	}
	if c.StateDir == "" {
		return fmt.Errorf("%w: state directory must not be empty", ErrMissingRequired)
	}
	if c.CacheDir == "" {
		return fmt.Errorf("%w: cache directory must not be empty", ErrMissingRequired)
	}
	if err := validateBaseURL("GHDRIVE_API_BASE", c.GitHubAPIBase, c.AllowInsecureHTTP); err != nil {
		return err
	}
	if err := validateBaseURL("GHDRIVE_UPLOAD_BASE", c.GitHubUploadBase, c.AllowInsecureHTTP); err != nil {
		return err
	}
	return nil
}

// resolveSecret applies precedence: explicit > process env > env file.
// Setting both direct and *_FILE at the same precedence level returns ErrAmbiguousSecret.
func resolveSecret(
	explicit string,
	directKey, fileKey string,
	fileVars map[string]string,
	strictPerms bool,
	warn func(string),
	trimAll bool,
) (Secret, error) {
	if explicit != "" {
		if trimAll {
			explicit = strings.TrimSpace(explicit)
		}
		return NewSecret(explicit), nil
	}

	envDirect, hasEnvDirect := os.LookupEnv(directKey)
	envFile, hasEnvFile := os.LookupEnv(fileKey)
	envDirectSet := hasEnvDirect && strings.TrimSpace(envDirect) != ""
	envFileSet := hasEnvFile && strings.TrimSpace(envFile) != ""
	if envDirectSet && envFileSet {
		return Secret{}, fmt.Errorf("%w: both %s and %s are set in environment", ErrAmbiguousSecret, directKey, fileKey)
	}
	if envDirectSet {
		val := envDirect
		if trimAll {
			val = strings.TrimSpace(val)
		}
		return NewSecret(val), nil
	}
	if envFileSet {
		return loadSecretFile(strings.TrimSpace(envFile), strictPerms, warn)
	}

	fileDirect := fileVars[directKey]
	fileFile := fileVars[fileKey]
	fileDirectSet := strings.TrimSpace(fileDirect) != ""
	fileFileSet := strings.TrimSpace(fileFile) != ""
	if fileDirectSet && fileFileSet {
		return Secret{}, fmt.Errorf("%w: both %s and %s are set in env file", ErrAmbiguousSecret, directKey, fileKey)
	}
	if fileDirectSet {
		val := fileDirect
		if trimAll {
			val = strings.TrimSpace(val)
		}
		return NewSecret(val), nil
	}
	if fileFileSet {
		return loadSecretFile(strings.TrimSpace(fileFile), strictPerms, warn)
	}
	return Secret{}, nil
}

func parseRepo(repo string) (string, string, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", "", fmt.Errorf("%w: GHDRIVE_REPO is required (expected owner/repo)", ErrMissingRequired)
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("%w: %q (expected owner/repo)", ErrInvalidRepo, repo)
	}
	if owner == "." || owner == ".." || name == "." || name == ".." {
		return "", "", fmt.Errorf("%w: %q (disallowed path segment)", ErrInvalidRepo, repo)
	}
	if !repoPartRe.MatchString(owner) || !repoPartRe.MatchString(name) {
		return "", "", fmt.Errorf("%w: %q (contains unsupported characters)", ErrInvalidRepo, repo)
	}
	return owner, name, nil
}

func validateBaseURL(name, raw string, allowInsecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%w: %s=%q", ErrInvalidURL, name, raw)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		return nil
	case "http":
		if allowInsecure || isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("%w: %s=%q must use https:// (http:// only allowed for loopback hosts)", ErrInvalidURL, name, raw)
	default:
		return fmt.Errorf("%w: %s=%q has unsupported scheme %q", ErrInvalidURL, name, raw, u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func defaultStateDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return cleanExpandedDir(filepath.Join(xdg, "ghdrive"))
	}
	if runtime.GOOS == "windows" {
		if base := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); base != "" {
			return filepath.Clean(filepath.Join(base, "ghdrive", "state")), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Join(home, ".local", "state", "ghdrive")), nil
}

func defaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", err
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Clean(filepath.Join(base, "ghdrive")), nil
}

func cleanExpandedDir(p string) (string, error) {
	expanded, err := expandHome(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(expanded), nil
}

func expandHome(p string) (string, error) {
	if p == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
