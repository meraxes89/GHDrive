package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/storage"
)

func TestMaskToken_StrictStaticPrefixes(t *testing.T) {
	if got := maskToken("github_pat_1234567890abcdef"); got != "github_pat_****" {
		t.Fatalf("unexpected mask: %q", got)
	}
	if got := maskToken("ghp_secret12345"); got != "ghp_****" {
		t.Fatalf("unexpected mask: %q", got)
	}
	if got := maskToken("custom_secret_token_xyz"); got != "****" {
		t.Fatalf("unknown prefix must not leak chars, got %q", got)
	}
}

func TestSetupWizard_Mode3WrongPassphraseDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.env")
	storeDir := filepath.Join(dir, "store")
	st, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Seed a real vault so ListVolumes returns meta-vault.
	params := crypto.KDFParams{Time: 2, MemoryKiB: 32 * 1024, Threads: 1}
	_, kr, err := manifest.InitVault(context.Background(), st, []byte("correct-horse-battery"), params)
	if err != nil {
		t.Fatal(err)
	}
	kr.Close()

	// Mode 3, repo, pivot=no needed, wrong passphrase -> then right passphrase, keyMode=1 (prompt), save=y.
	secrets := [][]byte{
		[]byte("ghp_testtoken123"),
		[]byte("wrong-passphrase"),
		[]byte("correct-horse-battery"),
	}
	secIdx := 0
	in := strings.Join([]string{
		"3",           // Second device
		"alice/vault", // repo
		"1",           // prompt every time
		"y",           // save
	}, "\n") + "\n"
	var out bytes.Buffer

	verified := false
	err = RunSetupWizard(context.Background(), SetupDeps{
		Prompter: &Prompter{
			In:      strings.NewReader(in),
			Out:     &out,
			IsTTYIn: true,
			ReadSecret: func(string) ([]byte, error) {
				b := append([]byte(nil), secrets[secIdx]...)
				secIdx++
				return b, nil
			},
		},
		ConfigPath: cfgPath,
		StateDir:   filepath.Join(dir, "state"),
		StoreFactory: func(config.Config) (storage.BlobStore, error) {
			return storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
		},
		VaultVerifier: func(ctx context.Context, s storage.BlobStore, pass []byte) error {
			if string(pass) != "correct-horse-battery" {
				return crypto.ErrAuthFailed
			}
			verified = true
			return nil
		},
		SyncRunner: func(context.Context, config.Config, storage.BlobStore, []byte) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("wizard failed: %v\nout:\n%s", err, out.String())
	}
	if !verified {
		t.Fatal("expected passphrase verified in memory")
	}
	if !strings.Contains(out.String(), "Wrong passphrase") {
		t.Fatalf("expected retry message on wrong passphrase, got:\n%s", out.String())
	}
	vals, err := config.ParseDotEnv(cfgPath)
	if err != nil {
		t.Fatalf("expected config.env written after success: %v", err)
	}
	if _, hasDev := vals["GHDRIVE_DEVICE_ID"]; hasDev {
		t.Fatal("GHDRIVE_DEVICE_ID must never be written to config.env")
	}
	if vals["GHDRIVE_REPO"] != "alice/vault" {
		t.Fatalf("unexpected repo: %q", vals["GHDRIVE_REPO"])
	}
}

func TestSetupWizard_Mode2PivotToMode3WhenVaultExists(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.env")
	storeDir := filepath.Join(dir, "store")
	st, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	params := crypto.KDFParams{Time: 2, MemoryKiB: 32 * 1024, Threads: 1}
	_, kr, err := manifest.InitVault(context.Background(), st, []byte("secret-pass-123"), params)
	if err != nil {
		t.Fatal(err)
	}
	kr.Close()
	_ = st.Close()

	secrets := [][]byte{
		[]byte("ghp_tok"),
		[]byte("secret-pass-123"),
	}
	secIdx := 0
	in := strings.Join([]string{
		"2",           // New vault (will auto-pivot!)
		"alice/vault", // repo
		"y",           // accept pivot to second device
		"1",           // prompt every time
		"y",           // save
	}, "\n") + "\n"
	var out bytes.Buffer

	synced := false
	err = RunSetupWizard(context.Background(), SetupDeps{
		Prompter: &Prompter{
			In:      strings.NewReader(in),
			Out:     &out,
			IsTTYIn: true,
			ReadSecret: func(string) ([]byte, error) {
				b := append([]byte(nil), secrets[secIdx]...)
				secIdx++
				return b, nil
			},
		},
		ConfigPath: cfgPath,
		StateDir:   filepath.Join(dir, "state"),
		StoreFactory: func(config.Config) (storage.BlobStore, error) {
			return storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
		},
		VaultVerifier: func(context.Context, storage.BlobStore, []byte) error { return nil },
		SyncRunner: func(context.Context, config.Config, storage.BlobStore, []byte) error {
			synced = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("wizard pivot failed: %v\nout:\n%s", err, out.String())
	}
	if !synced {
		t.Fatal("expected SyncRunner called after Mode 2 -> Mode 3 pivot")
	}
}

func TestCLI_SetupNonTTYAndReadOnlyFlags(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.env")

	// Non-TTY interactive setup must exit 2.
	var stdout, stderr bytes.Buffer
	code := Execute([]string{"setup", "--env", cfgPath}, IOStreams{
		In:  strings.NewReader(""),
		Out: &stdout,
		Err: &stderr,
	})
	if code != ExitUsageConfigAuth {
		t.Fatalf("expected exit 2 on non-TTY setup, got %d (stderr=%q)", code, stderr.String())
	}

	// --path --json must exit 0 even on non-TTY.
	stdout.Reset()
	stderr.Reset()
	code = Execute([]string{"setup", "--env", cfgPath, "--path", "--json"}, IOStreams{
		In:  strings.NewReader(""),
		Out: &stdout,
		Err: &stderr,
	})
	var pathResp struct {
		ConfigPath string `json:"config_path"`
	}
	if code != ExitOK || json.Unmarshal(stdout.Bytes(), &pathResp) != nil || pathResp.ConfigPath != cfgPath {
		t.Fatalf("expected --path --json exit 0 with config_path=%q, got code=%d out=%q err=%q", cfgPath, code, stdout.String(), stderr.String())
	}

	// --show --json masks token strictly.
	if err := config.UpdateEnvKeys(cfgPath, config.EnvPatch{
		Set: map[string]string{
			"GHDRIVE_REPO":  "alice/backup",
			"GHDRIVE_TOKEN": "ghp_supersecret999",
		},
	}); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute([]string{"setup", "--env", cfgPath, "--show", "--json"}, IOStreams{
		In:  strings.NewReader(""),
		Out: &stdout,
		Err: &stderr,
	})
	if code != ExitOK {
		t.Fatalf("expected --show --json exit 0, got %d (err=%q)", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "supersecret999") {
		t.Fatalf("token leaked in --show output: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "ghp_****") {
		t.Fatalf("expected masked prefix in --show output: %s", stdout.String())
	}
}

func TestClassifyAccessError(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantHeadline string
		wantHintSub  string
	}{
		{
			name:         "termux dns [::1]:53",
			err:          errors.New(`Get "https://api.github.com/repos/a/b": dial tcp: lookup api.github.com on [::1]:53: connection refused`),
			wantHeadline: "DNS lookup failed ([::1]:53 connection refused)",
			wantHintSub:  "resolv.conf",
		},
		{
			name:         "tls cert",
			err:          errors.New("x509: certificate signed by unknown authority"),
			wantHeadline: "TLS certificate verification failed",
			wantHintSub:  "SSL_CERT_FILE",
		},
		{
			name:         "unauthorized",
			err:          storage.ErrUnauthorized,
			wantHeadline: "GitHub rejected this token (401 Unauthorized)",
			wantHintSub:  "expired",
		},
		{
			name:         "forbidden",
			err:          &storage.StatusError{StatusCode: 403, Err: storage.ErrUnauthorized},
			wantHeadline: "Token lacks permission (403 Forbidden)",
			wantHintSub:  "Contents = Read and write",
		},
		{
			name:         "not found",
			err:          storage.ErrNotFound,
			wantHeadline: "Repository not found (404)",
			wantHintSub:  "owner/name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head, hint := ClassifyAccessError(tc.err)
			if head != tc.wantHeadline {
				t.Fatalf("headline = %q, want %q", head, tc.wantHeadline)
			}
			if !strings.Contains(hint, tc.wantHintSub) {
				t.Fatalf("hint = %q, want substring %q", hint, tc.wantHintSub)
			}
		})
	}
}

func TestValidateRepoSlug(t *testing.T) {
	for _, bad := range []string{"", "sireendrive1", "/repo", "owner/", "a/b/c", "alice/my repo"} {
		if err := validateRepoSlug(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	for _, good := range []string{"alice/my-backup", "meraxes89/GHDrive"} {
		if err := validateRepoSlug(good); err != nil {
			t.Errorf("unexpected error for %q: %v", good, err)
		}
	}
}

func TestSetupWizard_InvalidRepoDoesNotBecomeDefault(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.env")
	storeDir := filepath.Join(dir, "store")
	if _, err := storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{}); err != nil {
		t.Fatal(err)
	}
	secrets := [][]byte{
		[]byte("ghp_tok"),
		[]byte("correct-horse-battery"),
		[]byte("correct-horse-battery"),
	}
	secIdx := 0
	in := strings.Join([]string{
		"2",            // New vault
		"sireendrive1", // invalid (no slash)
		"alice/vault",  // valid
		"1",            // prompt every time
		"y",            // save
	}, "\n") + "\n"
	var out bytes.Buffer

	err := RunSetupWizard(context.Background(), SetupDeps{
		Prompter: &Prompter{
			In:      strings.NewReader(in),
			Out:     &out,
			IsTTYIn: true,
			ReadSecret: func(string) ([]byte, error) {
				b := append([]byte(nil), secrets[secIdx]...)
				secIdx++
				return b, nil
			},
		},
		ConfigPath: cfgPath,
		StateDir:   filepath.Join(dir, "state"),
		StoreFactory: func(config.Config) (storage.BlobStore, error) {
			return storage.NewLocalFSStore(storeDir, storage.LocalFSOptions{})
		},
		VaultIniter: func(context.Context, config.Config, storage.BlobStore, []byte) (string, error) {
			return "v-test", nil
		},
	})
	if err != nil {
		t.Fatalf("wizard failed: %v\nout:\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "[sireendrive1]") {
		t.Fatalf("invalid repo must never become default on retry, got:\n%s", out.String())
	}
}
