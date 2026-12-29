package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRegression_DeviceIDLivesInStateDirNotCacheDir ensures clearing CacheDir
// never rotates or orphans a machine's persistent device identity.
func TestRegression_DeviceIDLivesInStateDirNotCacheDir(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	cacheDir := filepath.Join(root, "cache")

	cfg1, err := Load(LoadOptions{
		Repo:     "owner/repo",
		Token:    "tok",
		Key:      "key",
		StateDir: stateDir,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("first Load: %v", err)
	}

	// Simulate user/OS wiping the cache directory completely.
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, deviceIDFileName)); !os.IsNotExist(err) {
		t.Fatalf("device_id must not be written into CacheDir")
	}

	cfg2, err := Load(LoadOptions{
		Repo:     "owner/repo",
		Token:    "tok",
		Key:      "key",
		StateDir: stateDir,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if cfg1.DeviceID != cfg2.DeviceID {
		t.Fatalf("device_id changed after clearing CacheDir: %q -> %q", cfg1.DeviceID, cfg2.DeviceID)
	}
}

// TestRegression_DisableDeviceIDWriteLeavesNoFile ensures dry-run/ephemeral
// loads do not create state files on disk.
func TestRegression_DisableDeviceIDWriteLeavesNoFile(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	cacheDir := filepath.Join(t.TempDir(), "cache")

	cfg, err := Load(LoadOptions{
		Repo:                 "owner/repo",
		Token:                "tok",
		Key:                  "key",
		StateDir:             stateDir,
		CacheDir:             cacheDir,
		DisableDeviceIDWrite: true,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !deviceIDRe.MatchString(cfg.DeviceID) {
		t.Fatalf("ephemeral device ID invalid: %q", cfg.DeviceID)
	}
	if _, err := os.Stat(filepath.Join(stateDir, deviceIDFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no device_id file when DisableDeviceIDWrite=true")
	}
}

// TestRegression_SecretCrossLayerOverrideNotAmbiguous verifies that a higher
// precedence secret source cleanly overrides a lower precedence *_FILE source
// without triggering ErrAmbiguousSecret.
func TestRegression_SecretCrossLayerOverrideNotAmbiguous(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "tok")
	if err := os.WriteFile(tokFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(dir, ".env.local")
	envContent := "GHDRIVE_REPO=owner/repo\nGHDRIVE_TOKEN_FILE=" + tokFile + "\nGHDRIVE_KEY=file-key\n"
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Process env direct token overrides env-file TOKEN_FILE.
	t.Setenv("GHDRIVE_TOKEN", "from-env")
	cfg, err := Load(LoadOptions{
		EnvFile:  envPath,
		StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"),
	})
	if err != nil {
		t.Fatalf("unexpected error when env overrides file *_FILE: %v", err)
	}
	if cfg.Token.Expose() != "from-env" {
		t.Fatalf("Token = %q, want from-env", cfg.Token.Expose())
	}

	// LoadOptions token overrides process env TOKEN_FILE too.
	t.Setenv("GHDRIVE_TOKEN", "")
	t.Setenv("GHDRIVE_TOKEN_FILE", tokFile)
	cfg2, err := Load(LoadOptions{
		EnvFile:  envPath,
		Token:    "from-opts",
		StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"),
	})
	if err != nil {
		t.Fatalf("unexpected error when LoadOptions overrides env *_FILE: %v", err)
	}
	if cfg2.Token.Expose() != "from-opts" {
		t.Fatalf("Token = %q, want from-opts", cfg2.Token.Expose())
	}
}

// TestRegression_EnvFileSameLevelAmbiguity ensures setting both KEY and KEY_FILE
// inside .env.local fails with ErrAmbiguousSecret.
func TestRegression_EnvFileSameLevelAmbiguity(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	if err := os.WriteFile(keyFile, []byte("secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(dir, ".env.local")
	content := "GHDRIVE_REPO=o/r\nGHDRIVE_TOKEN=tok\nGHDRIVE_KEY=inline\nGHDRIVE_KEY_FILE=" + keyFile + "\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Load(LoadOptions{
		EnvFile:  envPath,
		StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"),
	})
	if !errors.Is(err, ErrAmbiguousSecret) {
		t.Fatalf("expected ErrAmbiguousSecret, got %v", err)
	}
}

// TestRegression_NumericBounds locks min/max boundaries for Transfers,
// ChunkSize, and VolumeMaxAssets so future refactors cannot loosen them silently.
func TestRegression_NumericBounds(t *testing.T) {
	base := func(transfers int, chunkSize int64, maxAssets int) error {
		_, err := Load(LoadOptions{
			Repo:                 "owner/repo",
			Token:                "tok",
			Key:                  "key",
			StateDir:             filepath.Join(t.TempDir(), "state"),
			CacheDir:             filepath.Join(t.TempDir(), "cache"),
			DisableDeviceIDWrite: true,
			Transfers:            transfers,
			ChunkSize:            chunkSize,
			VolumeMaxAssets:      maxAssets,
		})
		return err
	}

	// Valid boundary values.
	if err := base(1, 4*1024*1024, 1); err != nil {
		t.Fatalf("min bounds rejected: %v", err)
	}
	if err := base(64, 1024*1024*1024, 999); err != nil {
		t.Fatalf("max bounds rejected: %v", err)
	}

	// Out-of-range values must return ErrInvalidRange.
	if err := base(65, DefaultChunkSize, DefaultVolumeMaxAssets); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("transfers=65 expected ErrInvalidRange, got %v", err)
	}
	if err := base(-1, DefaultChunkSize, DefaultVolumeMaxAssets); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("transfers=-1 expected ErrInvalidRange, got %v", err)
	}
	if err := base(DefaultTransfers, 2*1024*1024, DefaultVolumeMaxAssets); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("chunk=2MiB expected ErrInvalidRange, got %v", err)
	}
	if err := base(DefaultTransfers, 1024*1024*1024+DefaultFrameSize, DefaultVolumeMaxAssets); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("chunk>1GiB expected ErrInvalidRange, got %v", err)
	}
	if err := base(DefaultTransfers, DefaultChunkSize, 1000); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("volumeMaxAssets=1000 expected ErrInvalidRange, got %v", err)
	}
}

// TestRegression_TokenNewlineRejected ensures HTTP header injection via
// newline-bearing tokens is always blocked.
func TestRegression_TokenNewlineRejected(t *testing.T) {
	for _, tok := range []string{"abc\ndef", "abc\r\ndef", "abc\rdef"} {
		_, err := Load(LoadOptions{
			Repo:                 "owner/repo",
			Token:                tok,
			Key:                  "key",
			StateDir:             filepath.Join(t.TempDir(), "state"),
			CacheDir:             filepath.Join(t.TempDir(), "cache"),
			DisableDeviceIDWrite: true,
		})
		if !errors.Is(err, ErrMissingRequired) {
			t.Fatalf("token %q expected rejection, got %v", tok, err)
		}
	}
}

// TestRegression_ConfigJSONContract locks the serialized JSON shape so secret
// fields are never accidentally exposed when Config is marshaled.
func TestRegression_ConfigJSONContract(t *testing.T) {
	cfg, err := Load(LoadOptions{
		Repo:                 "meraxes89/GHDrive",
		Token:                "ghp_secret",
		Key:                  "passphrase_secret",
		DeviceID:             "dev-01",
		StateDir:             filepath.Join(t.TempDir(), "state"),
		CacheDir:             filepath.Join(t.TempDir(), "cache"),
		DisableDeviceIDWrite: true,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	for _, forbidden := range []string{"Token", "token", "Key", "key", "AllowInsecureHTTP"} {
		if _, exists := m[forbidden]; exists {
			t.Fatalf("forbidden field %q leaked in Config JSON: %s", forbidden, raw)
		}
	}
	if m["repo"] != "meraxes89/GHDrive" || m["device_id"] != "dev-01" {
		t.Fatalf("unexpected Config JSON fields: %v", m)
	}
}

// TestRegression_DotEnvErrorContext checks that malformed lines always include
// file:line context for fast debugging.
func TestRegression_DotEnvErrorContext(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"missing equals", "FOO\n", ":1:"},
		{"empty key", "=bar\n", ":1:"},
		{"unterminated single quote", "A=1\nB='oops\n", ":2:"},
		{"unterminated double quote", "A=1\nB=\"oops\n", ":2:"},
	}
	dir := t.TempDir()
	for _, tc := range cases {
		p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".env")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ParseDotEnv(p)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

// TestRegression_IgnoreEdgeCases covers Windows separators, trailing globstar,
// re-inclusion after ignore, escaped '!', and missing ignore file behavior.
func TestRegression_IgnoreEdgeCases(t *testing.T) {
	// Missing file must return an empty matcher without error.
	empty, err := LoadIgnoreFile(filepath.Join(t.TempDir(), ".ghdriveignore"))
	if err != nil {
		t.Fatalf("missing ignore file returned error: %v", err)
	}
	if empty.Match("anything.txt", false) {
		t.Fatal("empty matcher should not ignore files")
	}

	m, err := NewIgnoreMatcher([]string{
		`\!important.txt`,
		`build/**`,
		`!build/keep.txt`,
		`a/**/b.go`,
	})
	if err != nil {
		t.Fatalf("NewIgnoreMatcher: %v", err)
	}

	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"!important.txt", false, true},
		{`build\out\app.bin`, false, true},
		{"build/keep.txt", false, false},
		{"a/b.go", false, true},
		{"a/x/y/b.go", false, true},
		{"a/x/c.go", false, false},
	}
	for _, tc := range cases {
		if got := m.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("Match(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}
}
