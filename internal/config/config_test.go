package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env.local")
	content := `
# Comment line
export GHDRIVE_REPO = owner/repo
GHDRIVE_TOKEN="tok_\"quoted\"_value" # inline comment
GHDRIVE_KEY='literal\nvalue'
EMPTY=
`
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := ParseDotEnv(envPath)
	if err != nil {
		t.Fatalf("ParseDotEnv failed: %v", err)
	}
	if got["GHDRIVE_REPO"] != "owner/repo" {
		t.Fatalf("repo = %q, want owner/repo", got["GHDRIVE_REPO"])
	}
	if got["GHDRIVE_TOKEN"] != `tok_"quoted"_value` {
		t.Fatalf("token = %q", got["GHDRIVE_TOKEN"])
	}
	if got["GHDRIVE_KEY"] != `literal\nvalue` {
		t.Fatalf("key = %q", got["GHDRIVE_KEY"])
	}
	if got["EMPTY"] != "" {
		t.Fatalf("empty = %q, want empty", got["EMPTY"])
	}
}

func TestParseDotEnvRejectsBadKeyAndDuplicate(t *testing.T) {
	dir := t.TempDir()

	badKey := filepath.Join(dir, "badkey.env")
	if err := os.WriteFile(badKey, []byte("1BAD=val\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseDotEnv(badKey); err == nil || !strings.Contains(err.Error(), ":1:") {
		t.Fatalf("expected file:line error for invalid key, got %v", err)
	}

	dup := filepath.Join(dir, "dup.env")
	if err := os.WriteFile(dup, []byte("FOO=1\nFOO=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseDotEnv(dup); err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("expected duplicate key error, got %v", err)
	}
}

func TestLoadPrecedenceAndExplicitEnvMissing(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "custom.env")
	stateDir := filepath.Join(dir, "state")
	cacheDir := filepath.Join(dir, "cache")
	if err := os.WriteFile(envPath, []byte("GHDRIVE_REPO=file-owner/file-repo\nGHDRIVE_TOKEN=file-token\nGHDRIVE_KEY=file-key\nGHDRIVE_TRANSFERS=2\nGHDRIVE_CHUNK_SIZE=16MiB\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GHDRIVE_REPO", "env-owner/env-repo")
	t.Setenv("GHDRIVE_TRANSFERS", "8")

	cfg, err := Load(LoadOptions{
		EnvFile:  envPath,
		Token:    "opt-token",
		StateDir: stateDir,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Repo != "env-owner/env-repo" {
		t.Fatalf("Repo = %q, want env-owner/env-repo", cfg.Repo)
	}
	if cfg.Token.Expose() != "opt-token" {
		t.Fatalf("Token = %q, want opt-token", cfg.Token.Expose())
	}
	if cfg.Key.Expose() != "file-key" {
		t.Fatalf("Key = %q, want file-key", cfg.Key.Expose())
	}
	if cfg.Transfers != 8 {
		t.Fatalf("Transfers = %d, want 8", cfg.Transfers)
	}
	if cfg.ChunkSize != 16*1024*1024 {
		t.Fatalf("ChunkSize = %d, want 16 MiB", cfg.ChunkSize)
	}
	if want := filepath.Join(stateDir, "repos", "env-owner__env-repo"); cfg.RepoStateDir() != want {
		t.Fatalf("RepoStateDir = %q, want %q", cfg.RepoStateDir(), want)
	}
	if want := filepath.Join(cacheDir, "repos", "env-owner__env-repo"); cfg.RepoCacheDir() != want {
		t.Fatalf("RepoCacheDir = %q, want %q", cfg.RepoCacheDir(), want)
	}

	_, err = Load(LoadOptions{EnvFile: filepath.Join(dir, "missing.env")})
	if !errors.Is(err, ErrEnvFileNotFound) {
		t.Fatalf("expected ErrEnvFileNotFound, got %v", err)
	}
}

func TestSecretRedaction(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	cacheDir := filepath.Join(t.TempDir(), "cache")
	const rawTok = "ghp_super_secret_token_value"
	const rawKey = "ultra_secret_passphrase_value"

	cfg, err := Load(LoadOptions{
		Repo:     "meraxes89/GHDrive",
		Token:    rawTok,
		Key:      rawKey,
		StateDir: stateDir,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	formatted := fmt.Sprintf("%v %+v %#v %s %s", cfg, cfg, cfg, cfg.Token, cfg.Key)
	if strings.Contains(formatted, rawTok) || strings.Contains(formatted, rawKey) {
		t.Fatalf("fmt leaked secret: %s", formatted)
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal(cfg): %v", err)
	}
	if strings.Contains(string(data), rawTok) || strings.Contains(string(data), rawKey) {
		t.Fatalf("json.Marshal leaked secret: %s", data)
	}

	// Standalone Secret JSON marshal must redact too.
	sData, err := json.Marshal(struct{ S Secret }{S: cfg.Token})
	if err != nil {
		t.Fatalf("json.Marshal(Secret): %v", err)
	}
	var decoded struct{ S string }
	if err := json.Unmarshal(sData, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(Secret): %v", err)
	}
	if strings.Contains(string(sData), rawTok) || decoded.S != "<redacted>" {
		t.Fatalf("unexpected Secret JSON: %s", sData)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	logger.Info("config loaded", "cfg", cfg, "token", cfg.Token, "key", cfg.Key)
	if strings.Contains(logBuf.String(), rawTok) || strings.Contains(logBuf.String(), rawKey) {
		t.Fatalf("slog leaked secret: %s", logBuf.String())
	}
}

func TestSecretFileAndAmbiguity(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	keyFile := filepath.Join(dir, "key")
	// Intentional leading/trailing space in passphrase, trailing CRLF stripped.
	if err := os.WriteFile(tokFile, []byte("file-tok-123\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte(" my passphrase \n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GHDRIVE_REPO", "owner/repo")
	t.Setenv("GHDRIVE_TOKEN_FILE", tokFile)
	t.Setenv("GHDRIVE_KEY_FILE", keyFile)

	cfg, err := Load(LoadOptions{
		StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"),
	})
	if err != nil {
		t.Fatalf("Load with *_FILE failed: %v", err)
	}
	if cfg.Token.Expose() != "file-tok-123" {
		t.Fatalf("token = %q", cfg.Token.Expose())
	}
	if cfg.Key.Expose() != " my passphrase " {
		t.Fatalf("key whitespace not preserved: %q", cfg.Key.Expose())
	}

	// Same precedence level ambiguity must fail.
	t.Setenv("GHDRIVE_TOKEN", "direct-tok")
	_, err = Load(LoadOptions{
		StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"),
	})
	if !errors.Is(err, ErrAmbiguousSecret) {
		t.Fatalf("expected ErrAmbiguousSecret, got %v", err)
	}
}

func TestStrictFilePerms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits not enforced on Windows")
	}
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env.local")
	if err := os.WriteFile(envPath, []byte("GHDRIVE_REPO=o/r\nGHDRIVE_TOKEN=t\nGHDRIVE_KEY=k\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ensure exact mode despite umask.
	if err := os.Chmod(envPath, 0o644); err != nil {
		t.Fatal(err)
	}

	var warned bool
	_, err := Load(LoadOptions{
		EnvFile:  envPath,
		StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"),
		WarnFunc: func(string) { warned = true },
	})
	if err != nil {
		t.Fatalf("expected warning only, got error: %v", err)
	}
	if !warned {
		t.Fatal("expected permission warning for mode 0644")
	}

	_, err = Load(LoadOptions{
		EnvFile:         envPath,
		StateDir:        filepath.Join(dir, "state"),
		CacheDir:        filepath.Join(dir, "cache"),
		StrictFilePerms: true,
	})
	if !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("expected ErrInsecurePermissions, got %v", err)
	}
}

func TestConcurrentDeviceIDCreation(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	cacheDir := filepath.Join(t.TempDir(), "cache")

	const workers = 16
	ids := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cfg, err := Load(LoadOptions{
				Repo:     "owner/repo",
				Token:    "tok",
				Key:      "key",
				StateDir: stateDir,
				CacheDir: cacheDir,
			})
			if err != nil {
				errs[idx] = err
				return
			}
			ids[idx] = cfg.DeviceID
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	first := ids[0]
	if first == "" {
		t.Fatal("empty DeviceID")
	}
	for i := 1; i < workers; i++ {
		if ids[i] != first {
			t.Fatalf("worker %d got DeviceID %q, want %q", i, ids[i], first)
		}
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(stateDir, deviceIDFileName))
		if err != nil {
			t.Fatalf("stat device_id: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("device_id mode = %04o, want 0600", info.Mode().Perm())
		}
	}
}

func TestCorruptDeviceIDFailsLoudly(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	idPath := filepath.Join(stateDir, deviceIDFileName)
	const corrupt = "NOT_VALID_ID!!!"
	if err := os.WriteFile(idPath, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Load(LoadOptions{
		Repo:     "owner/repo",
		Token:    "tok",
		Key:      "key",
		StateDir: stateDir,
		CacheDir: cacheDir,
	})
	if !errors.Is(err, ErrInvalidDeviceID) {
		t.Fatalf("expected ErrInvalidDeviceID, got %v", err)
	}

	after, _ := os.ReadFile(idPath)
	if string(after) != corrupt {
		t.Fatalf("corrupt device_id was overwritten: %q", string(after))
	}
}

func TestParseSizeAndChunkAlignment(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"67108864", 67108864},
		{"64MiB", 64 * 1024 * 1024},
		{"64M", 64 * 1024 * 1024},
		{"128mib", 128 * 1024 * 1024},
		{"1G", 1024 * 1024 * 1024},
		{"100KB", 100_000},
		{"2MB", 2_000_000},
		{"1GB", 1_000_000_000},
	}
	for _, tc := range cases {
		got, err := ParseSize(tc.in)
		if err != nil {
			t.Errorf("ParseSize(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{"", "0", "-4MiB", "1.5MiB", "10XB", "999999999999GB"} {
		if _, err := ParseSize(bad); !errors.Is(err, ErrInvalidSize) {
			t.Errorf("ParseSize(%q) expected ErrInvalidSize, got %v", bad, err)
		}
	}

	// Non-multiple of 4 MiB frame size must fail validation.
	_, err := Load(LoadOptions{
		Repo:      "owner/repo",
		Token:     "tok",
		Key:       "key",
		StateDir:  filepath.Join(t.TempDir(), "state"),
		CacheDir:  filepath.Join(t.TempDir(), "cache"),
		ChunkSize: 6 * 1024 * 1024,
	})
	if !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("expected ErrInvalidSize for unaligned chunk size, got %v", err)
	}
}

func TestURLHardening(t *testing.T) {
	base := func(api string, allowInsecure bool) error {
		_, err := Load(LoadOptions{
			Repo:              "owner/repo",
			Token:             "tok",
			Key:               "key",
			StateDir:          filepath.Join(t.TempDir(), "state"),
			CacheDir:          filepath.Join(t.TempDir(), "cache"),
			GitHubAPIBase:     api,
			AllowInsecureHTTP: allowInsecure,
		})
		return err
	}

	if err := base("http://api.github.com", false); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected ErrInvalidURL for http://api.github.com, got %v", err)
	}
	if err := base("http://127.0.0.1:8080", false); err != nil {
		t.Fatalf("expected loopback http to succeed, got %v", err)
	}
	if err := base("http://localhost:8080", false); err != nil {
		t.Fatalf("expected localhost http to succeed, got %v", err)
	}
	if err := base("http://[::1]:8080", false); err != nil {
		t.Fatalf("expected IPv6 loopback http to succeed, got %v", err)
	}
	if err := base("https://github.corp.local/api/v3", false); err != nil {
		t.Fatalf("expected https GHES to succeed, got %v", err)
	}
	if err := base("http://mock.internal", true); err != nil {
		t.Fatalf("expected AllowInsecureHTTP to permit http, got %v", err)
	}
}

func TestRepoValidation(t *testing.T) {
	for _, bad := range []string{"", "noslash", "a/b/c", "../repo", "owner/..", "/owner/repo"} {
		_, _, err := parseRepo(bad)
		if err == nil {
			t.Errorf("parseRepo(%q) expected error", bad)
		}
	}
	owner, name, err := parseRepo("meraxes89/GHDrive")
	if err != nil || owner != "meraxes89" || name != "GHDrive" {
		t.Fatalf("unexpected parseRepo result: %q %q %v", owner, name, err)
	}
}

func TestIgnoreMatcher(t *testing.T) {
	m, err := NewIgnoreMatcher([]string{
		"# comment",
		"*.log",
		"!important.log",
		"/root.txt",
		"dir/",
		"**/cache/**",
		`\#literal`,
	})
	if err != nil {
		t.Fatalf("NewIgnoreMatcher failed: %v", err)
	}

	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"app.log", false, true},
		{"sub/debug.log", false, true},
		{"important.log", false, false},
		{"sub/important.log", false, false},
		{"root.txt", false, true},
		{"nested/root.txt", false, false},
		{"dir", true, true},
		{"dir", false, false},
		{"dir/file.txt", false, true},
		{"a/b/cache/x.bin", false, true},
		{"cache/x.bin", false, true},
		{"#literal", false, true},
		{"keep.txt", false, false},
	}
	for _, tc := range cases {
		if got := m.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("Match(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}

	if _, err := NewIgnoreMatcher([]string{"[abc"}); !errors.Is(err, ErrInvalidIgnorePattern) {
		t.Fatalf("expected ErrInvalidIgnorePattern for malformed glob, got %v", err)
	}
}
