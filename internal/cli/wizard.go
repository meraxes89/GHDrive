package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/storage"
	"golang.org/x/term"
)

// Choice is one menu option presented by Prompter.Choose.
type Choice struct {
	Key   string
	Label string
}

// Prompter handles interactive prompts without mixing a bufio.Reader ahead of
// raw-FD term.ReadPassword calls.
type Prompter struct {
	In         io.Reader
	Out        io.Writer
	InFD       int
	IsTTYIn    bool
	ReadSecret func(prompt string) ([]byte, error)
}

func (p *Prompter) readLineRaw() (string, error) {
	var buf []byte
	var one [1]byte
	for {
		n, err := p.In.Read(one[:])
		if n > 0 {
			if one[0] == '\n' {
				break
			}
			if one[0] != '\r' {
				buf = append(buf, one[0])
			}
		}
		if err != nil {
			if err == io.EOF {
				if len(buf) == 0 {
					return "", io.EOF
				}
				break
			}
			return "", err
		}
	}
	return strings.TrimSpace(string(buf)), nil
}

// Input prompts for a single line with an optional default value on Enter.
func (p *Prompter) Input(prompt, defaultVal string) (string, error) {
	if defaultVal != "" {
		fmt.Fprintf(p.Out, "%s [%s]: ", prompt, defaultVal)
	} else {
		fmt.Fprintf(p.Out, "%s: ", prompt)
	}
	line, err := p.readLineRaw()
	if err != nil {
		return "", err
	}
	if line == "" {
		return defaultVal, nil
	}
	return line, nil
}

// Confirm prompts [Y/n] or [y/N] depending on defaultYes.
func (p *Prompter) Confirm(prompt string, defaultYes bool) (bool, error) {
	hint := "y/N"
	if defaultYes {
		hint = "Y/n"
	}
	for {
		fmt.Fprintf(p.Out, "%s [%s]: ", prompt, hint)
		line, err := p.readLineRaw()
		if err != nil {
			return false, err
		}
		if line == "" {
			return defaultYes, nil
		}
		switch strings.ToLower(line) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Fprintln(p.Out, "Please enter y or n.")
		}
	}
}

// Choose displays numbered/keyed options and returns the selected Choice.Key.
func (p *Prompter) Choose(prompt string, options []Choice, defaultKey string) (string, error) {
	fmt.Fprintln(p.Out, prompt)
	valid := make(map[string]bool, len(options))
	for _, opt := range options {
		def := ""
		if opt.Key == defaultKey {
			def = " (default)"
		}
		fmt.Fprintf(p.Out, "  %s) %s%s\n", opt.Key, opt.Label, def)
		valid[strings.ToLower(opt.Key)] = true
	}
	for {
		if defaultKey != "" {
			fmt.Fprintf(p.Out, "> [%s]: ", defaultKey)
		} else {
			fmt.Fprint(p.Out, "> ")
		}
		line, err := p.readLineRaw()
		if err != nil {
			return "", err
		}
		if line == "" && defaultKey != "" {
			return defaultKey, nil
		}
		low := strings.ToLower(line)
		if valid[low] {
			return low, nil
		}
		fmt.Fprintln(p.Out, "Invalid choice. Please try again.")
	}
}

func (p *Prompter) readHidden(prompt string) ([]byte, error) {
	if p.ReadSecret != nil {
		return p.ReadSecret(prompt)
	}
	if !p.IsTTYIn {
		return nil, usageErr("cannot read secret on non-TTY stdin")
	}
	oldState, err := term.GetState(p.InFD)
	if err != nil {
		return nil, usageErr("terminal state error: %v", err)
	}
	defer func() { _ = term.Restore(p.InFD, oldState) }()

	fmt.Fprint(p.Out, prompt)
	pw, err := term.ReadPassword(p.InFD)
	fmt.Fprintln(p.Out)
	if err != nil {
		return nil, usageErr("failed to read secret: %v", err)
	}
	return pw, nil
}

// maskToken masks GitHub tokens strictly by known static prefixes so no random
// secret characters are ever disclosed.
func maskToken(tok string) string {
	switch {
	case tok == "":
		return "(not set)"
	case strings.HasPrefix(tok, "github_pat_"):
		return "github_pat_****"
	case strings.HasPrefix(tok, "ghp_"):
		return "ghp_****"
	default:
		return "****"
	}
}

// SetupDeps bundles injectable dependencies for the interactive setup wizard.
type SetupDeps struct {
	Prompter      *Prompter
	Streams       IOStreams
	ConfigPath    string
	StateDir      string
	StoreFactory  func(cfg config.Config) (storage.BlobStore, error)
	VaultVerifier func(ctx context.Context, store storage.BlobStore, pass []byte) error
	VaultIniter   func(ctx context.Context, cfg config.Config, store storage.BlobStore, pass []byte) (string, error)
	SyncRunner    func(ctx context.Context, cfg config.Config, store storage.BlobStore, pass []byte) error
}

func (d *SetupDeps) fillDefaults() {
	if d.StoreFactory == nil {
		d.StoreFactory = func(cfg config.Config) (storage.BlobStore, error) {
			if cfg.LocalStore != "" {
				abs, err := filepath.Abs(cfg.LocalStore)
				if err != nil {
					return nil, err
				}
				return storage.NewLocalFSStore(abs, storage.LocalFSOptions{})
			}
			return storage.NewGitHubReleaseStore(cfg, storage.GitHubOptions{})
		}
	}
	if d.VaultVerifier == nil {
		d.VaultVerifier = func(ctx context.Context, store storage.BlobStore, pass []byte) error {
			_, kr, err := manifest.OpenVault(ctx, store, pass)
			if err != nil {
				return err
			}
			kr.Close()
			return nil
		}
	}
	if d.VaultIniter == nil {
		d.VaultIniter = func(ctx context.Context, cfg config.Config, store storage.BlobStore, pass []byte) (string, error) {
			params, err := crypto.DefaultKDFParams()
			if err != nil {
				return "", err
			}
			vh, kr, err := manifest.InitVault(ctx, store, pass, params)
			if err != nil {
				return "", err
			}
			kr.Close()
			idx, err := manifest.OpenIndex(cfg.RepoStateDir())
			if err != nil {
				return "", err
			}
			defer idx.Close()
			_ = idx.SetState("vault_id", vh.VaultID)
			return vh.VaultID, nil
		}
	}
	if d.SyncRunner == nil {
		d.SyncRunner = func(ctx context.Context, cfg config.Config, store storage.BlobStore, pass []byte) error {
			vh, kr, err := manifest.OpenVault(ctx, store, pass)
			if err != nil {
				return err
			}
			defer kr.Close()
			idx, err := manifest.OpenIndex(cfg.RepoStateDir())
			if err != nil {
				return err
			}
			defer idx.Close()
			_ = idx.SetState("vault_id", vh.VaultID)
			mgr := &manifest.Manager{
				Store:          store,
				Keyring:        kr,
				Index:          idx,
				DeviceID:       cfg.DeviceID,
				VolumeMaxAsset: cfg.VolumeMaxAssets,
			}
			_, err = mgr.SyncPull(ctx)
			return err
		}
	}
}

type keyStorageMode int

const (
	keyStorePrompt keyStorageMode = iota // most private: nothing written to disk
	keyStoreFile                         // <ConfigDir>/vault.key (mode 0600)
	keyStoreEnv                          // GHDRIVE_KEY inside config.env (mode 0600)
)

// RunSetupWizard executes either the First-Time Setup flow or the
// Already-Configured Lifecycle Menu.
func RunSetupWizard(ctx context.Context, deps SetupDeps) error {
	deps.fillDefaults()
	p := deps.Prompter
	out := p.Out

	// Warn if ConfigPath sits inside a Git working tree.
	warnIfInsideGitRepo(out, deps.ConfigPath)

	// If config already exists, present the rclone-style lifecycle menu.
	if _, err := os.Stat(deps.ConfigPath); err == nil {
		return runLifecycleMenu(ctx, deps)
	}
	return runFirstTimeWizard(ctx, deps)
}

func warnIfInsideGitRepo(out io.Writer, cfgPath string) {
	dir := filepath.Dir(cfgPath)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			fmt.Fprintf(out, "warning: %s is inside a Git repository — make sure it is in .gitignore!\n", cfgPath)
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

func runLifecycleMenu(ctx context.Context, deps SetupDeps) error {
	p := deps.Prompter
	out := p.Out

	vals, _ := config.ParseDotEnv(deps.ConfigPath)
	repo := vals["GHDRIVE_REPO"]
	if ls := vals["GHDRIVE_LOCAL_STORE"]; ls != "" {
		repo = "local sandbox (" + ls + ")"
	}
	tokMask := maskToken(vals["GHDRIVE_TOKEN"])
	keyMode := "prompt every time"
	if vals["GHDRIVE_KEY_FILE"] != "" {
		keyMode = "key file (" + vals["GHDRIVE_KEY_FILE"] + ")"
	} else if vals["GHDRIVE_KEY"] != "" {
		keyMode = "stored in config file"
	}

	fmt.Fprintf(out, "\nActive config: %s\n", deps.ConfigPath)
	fmt.Fprintf(out, "  Backend:     %s\n", repo)
	fmt.Fprintf(out, "  Token:       %s\n", tokMask)
	fmt.Fprintf(out, "  Passphrase:  %s\n\n", keyMode)

	choice, err := p.Choose("What would you like to do?", []Choice{
		{Key: "1", Label: "Rotate GitHub token (verifies before saving)"},
		{Key: "2", Label: "Change passphrase storage (prompt / key file / config file)"},
		{Key: "3", Label: "Set up / switch to another vault"},
		{Key: "4", Label: "Remove local config file (remote vault untouched)"},
		{Key: "q", Label: "Quit"},
	}, "q")
	if err != nil || choice == "q" {
		return err
	}

	switch choice {
	case "1":
		return rotateTokenInteractive(ctx, deps, vals["GHDRIVE_REPO"])
	case "2":
		return changeKeyStorageInteractive(deps, vals)
	case "3":
		return runFirstTimeWizard(ctx, deps)
	case "4":
		ok, err := p.Confirm(fmt.Sprintf("Remove %s? (remote data is untouched)", deps.ConfigPath), false)
		if err != nil || !ok {
			return err
		}
		if err := os.Remove(deps.ConfigPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "Removed %s\n", deps.ConfigPath)
		return nil
	}
	return nil
}

func rotateTokenInteractive(ctx context.Context, deps SetupDeps, repo string) error {
	p := deps.Prompter
	out := p.Out
	if repo == "" {
		return usageErr("no GHDRIVE_REPO configured in %s", deps.ConfigPath)
	}
	for {
		tok, err := p.readHidden("New GitHub token: ")
		if err != nil {
			return err
		}
		tokStr := strings.TrimSpace(string(tok))
		zeroBytes(tok)
		if tokStr == "" {
			fmt.Fprintln(out, "Token cannot be empty. Try again.")
			continue
		}
		cfg, err := buildTempGitHubConfig(repo, tokStr, deps.StateDir)
		if err != nil {
			fmt.Fprintf(out, "Invalid config: %v\n", err)
			continue
		}
		store, err := deps.StoreFactory(cfg)
		if err != nil {
			fmt.Fprintf(out, "Error: %v\n", err)
			continue
		}
		verr := store.VerifyAccess(ctx)
		_ = store.Close()
		if verr != nil {
			fmt.Fprintf(out, "Token check failed: %v\nCheck Contents: Read and write permission and try again.\n", verr)
			continue
		}
		if err := config.UpdateEnvKeys(deps.ConfigPath, config.EnvPatch{
			Set: map[string]string{"GHDRIVE_TOKEN": tokStr},
		}); err != nil {
			return err
		}
		fmt.Fprintf(out, "Updated GHDRIVE_TOKEN in %s (%s, verified)\n", deps.ConfigPath, maskToken(tokStr))
		return nil
	}
}

func changeKeyStorageInteractive(deps SetupDeps, vals map[string]string) error {
	p := deps.Prompter
	out := p.Out
	mode, err := chooseKeyStorage(p, filepath.Dir(deps.ConfigPath))
	if err != nil {
		return err
	}
	patch := config.EnvPatch{Set: map[string]string{}}
	var pw []byte
	defer zeroBytes(pw)

	if mode == keyStoreFile || mode == keyStoreEnv {
		pw, err = readValidatedPassphrase(p, false)
		if err != nil {
			return err
		}
	}
	oldKeyFile := vals["GHDRIVE_KEY_FILE"]
	keyFilePath := filepath.Join(filepath.Dir(deps.ConfigPath), "vault.key")

	switch mode {
	case keyStorePrompt:
		patch.Delete = []string{"GHDRIVE_KEY", "GHDRIVE_KEY_FILE"}
	case keyStoreFile:
		if err := writeSecretFile(keyFilePath, pw); err != nil {
			return err
		}
		patch.Set["GHDRIVE_KEY_FILE"] = keyFilePath
		patch.Delete = []string{"GHDRIVE_KEY"}
	case keyStoreEnv:
		patch.Set["GHDRIVE_KEY"] = string(pw)
		patch.Delete = []string{"GHDRIVE_KEY_FILE"}
	}
	if err := config.UpdateEnvKeys(deps.ConfigPath, patch); err != nil {
		return err
	}
	if oldKeyFile != "" && mode != keyStoreFile {
		if ok, _ := p.Confirm(fmt.Sprintf("Delete old key file %s?", oldKeyFile), true); ok {
			_ = os.Remove(oldKeyFile)
		}
	}
	fmt.Fprintf(out, "Updated passphrase storage in %s\n", deps.ConfigPath)
	return nil
}

func runFirstTimeWizard(ctx context.Context, deps SetupDeps) error {
	p := deps.Prompter
	out := p.Out

	fmt.Fprintln(out, "\nWelcome to GHDrive setup!")
	modeStr, err := p.Choose("Choose how to set up GHDrive:", []Choice{
		{Key: "1", Label: "Try GHDrive locally (offline sandbox, no GitHub needed)"},
		{Key: "2", Label: "Set up a NEW encrypted GitHub vault (first device)"},
		{Key: "3", Label: "Connect a SECOND device to an existing vault"},
		{Key: "q", Label: "Quit"},
	}, "2")
	if err != nil || modeStr == "q" {
		return err
	}

	var (
		isLocal    = modeStr == "1"
		isNewVault = modeStr == "2"
		localDir   string
		repo       string
		token      string
		isPrivate  = true
		store      storage.BlobStore
		tempCfg    config.Config
	)

	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()

	// Step 2: Backend coordinates & live pre-flight.
	if isLocal {
		defDir := filepath.Join(filepath.Dir(deps.ConfigPath), "sandbox-store")
		localDir, err = p.Input("Local sandbox folder", defDir)
		if err != nil {
			return err
		}
		absDir, err := filepath.Abs(localDir)
		if err != nil {
			return err
		}
		localDir = absDir
		if err := os.MkdirAll(localDir, 0o700); err != nil {
			return fmt.Errorf("cannot create sandbox folder: %w", err)
		}
		tempCfg = config.Config{
			Repo:       "local/sandbox",
			Owner:      "local",
			RepoName:   "sandbox",
			LocalStore: localDir,
			StateDir:   deps.StateDir,
		}
		store, err = deps.StoreFactory(tempCfg)
		if err != nil {
			return err
		}
		vols, _ := store.ListVolumes(ctx, "meta-")
		hasVault := false
		for _, v := range vols {
			if v.Tag == manifest.VaultTag {
				hasVault = true
				break
			}
		}
		isNewVault = !hasVault
	} else {
		fmt.Fprintln(out, "\nFine-grained GitHub token steps:")
		fmt.Fprintln(out, "  1) GitHub -> Settings -> Developer settings -> Fine-grained tokens")
		fmt.Fprintln(out, "  2) Repository access: Only select repositories -> pick private repo")
		fmt.Fprintln(out, "  3) Repository permissions: Contents = Read and write")

		for {
			repo, err = p.Input("GitHub repository (owner/name)", repo)
			if err != nil {
				return err
			}
			owner, name, ok := strings.Cut(repo, "/")
			if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
				fmt.Fprintln(out, "Please enter a valid owner/name (example: alice/my-backup).")
				continue
			}

			tokBytes, err := p.readHidden("GitHub token (hidden): ")
			if err != nil {
				return err
			}
			tok := strings.TrimSpace(string(tokBytes))
			zeroBytes(tokBytes)
			if tok == "" {
				fmt.Fprintln(out, "Token cannot be empty. Try again.")
				continue
			}

			candCfg, err := buildTempGitHubConfig(repo, tok, deps.StateDir)
			if err != nil {
				fmt.Fprintf(out, "Invalid config: %v\n", err)
				continue
			}
			candStore, err := deps.StoreFactory(candCfg)
			if err != nil {
				fmt.Fprintf(out, "Error creating client: %v\n", err)
				continue
			}

			// Inspect repo visibility & permissions when using GitHubReleaseStore.
			if gh, ok := candStore.(*storage.GitHubReleaseStore); ok {
				info, ierr := gh.InspectRepo(ctx)
				if ierr != nil {
					_ = candStore.Close()
					fmt.Fprintf(out, "Access check failed: %v\nVerify repo name and token permissions, then try again.\n", ierr)
					continue
				}
				if info.Archived {
					_ = candStore.Close()
					fmt.Fprintln(out, "Repository is archived (read-only). Pick an active repository.")
					continue
				}
				if !info.CanPush {
					_ = candStore.Close()
					fmt.Fprintln(out, "Token lacks write permission. Enable Contents: Read and write and try again.")
					continue
				}
				isPrivate = info.Private
				if !info.Private && isNewVault {
					fmt.Fprintln(out, "warning: This repository is PUBLIC (volume counts & blob sizes will be visible).")
					ans, _ := p.Input("Press Enter to re-check after making private, or type 'public' to continue", "")
					if !strings.EqualFold(ans, "public") {
						_ = candStore.Close()
						continue
					}
				}
			} else if verr := candStore.VerifyAccess(ctx); verr != nil {
				_ = candStore.Close()
				fmt.Fprintf(out, "Access check failed: %v\nTry again.\n", verr)
				continue
			}

			// Smart Mode 2 <-> Mode 3 vault-existence pivot.
			vols, lerr := candStore.ListVolumes(ctx, "meta-")
			if lerr != nil {
				_ = candStore.Close()
				fmt.Fprintf(out, "Could not list volumes: %v\n", lerr)
				continue
			}
			hasVault := false
			for _, v := range vols {
				if v.Tag == manifest.VaultTag {
					hasVault = true
					break
				}
			}
			if isNewVault && hasVault {
				pivot, perr := p.Confirm("A vault already exists in this repo. Connect as a second device instead?", true)
				if perr != nil {
					_ = candStore.Close()
					return perr
				}
				if !pivot {
					_ = candStore.Close()
					continue
				}
				isNewVault = false
			} else if !isNewVault && !hasVault {
				pivot, perr := p.Confirm("No vault found in this repo. Initialize a NEW vault here?", false)
				if perr != nil {
					_ = candStore.Close()
					return perr
				}
				if !pivot {
					_ = candStore.Close()
					continue
				}
				isNewVault = true
			}

			token = tok
			tempCfg = candCfg
			store = candStore
			break
		}
	}

	// Step 3: Passphrase (in-memory verify for existing vault BEFORE writing any file!).
	var pw []byte
	defer zeroBytes(pw)
	for {
		pw, err = readValidatedPassphrase(p, isNewVault)
		if err != nil {
			return err
		}
		if isNewVault {
			fmt.Fprintln(out, "Save this passphrase in a password manager — there is no recovery if lost.")
			break
		}
		fmt.Fprintln(out, "Verifying passphrase against vault...")
		if verr := deps.VaultVerifier(ctx, store, pw); verr != nil {
			zeroBytes(pw)
			if errors.Is(verr, crypto.ErrAuthFailed) {
				fmt.Fprintln(out, "Wrong passphrase for this vault — try again.")
				continue
			}
			return verr
		}
		fmt.Fprintln(out, "Passphrase verified.")
		break
	}

	keyMode, err := chooseKeyStorage(p, filepath.Dir(deps.ConfigPath))
	if err != nil {
		return err
	}

	// Step 4: Redacted summary & confirm before writing anything.
	keyFilePath := filepath.Join(filepath.Dir(deps.ConfigPath), "vault.key")
	for {
		fmt.Fprintln(out, "\nSummary:")
		fmt.Fprintf(out, "  Config file:  %s (mode 0600)\n", deps.ConfigPath)
		if isLocal {
			fmt.Fprintf(out, "  Backend:      Local sandbox (%s)\n", localDir)
		} else {
			vis := "private"
			if !isPrivate {
				vis = "PUBLIC"
			}
			fmt.Fprintf(out, "  Backend:      GitHub Releases (%s, %s)\n", repo, vis)
			fmt.Fprintf(out, "  Token:        %s (verified)\n", maskToken(token))
		}
		switch keyMode {
		case keyStorePrompt:
			fmt.Fprintln(out, "  Passphrase:   prompt every time (not saved)")
		case keyStoreFile:
			fmt.Fprintf(out, "  Passphrase:   key file (%s, mode 0600)\n", keyFilePath)
		case keyStoreEnv:
			fmt.Fprintln(out, "  Passphrase:   stored in config file (mode 0600)")
		}
		fmt.Fprintln(out, "  Device ID:    auto-generated per device (not saved in config)")

		action, cerr := p.Choose("Save this configuration?", []Choice{
			{Key: "y", Label: "Save & finish"},
			{Key: "d", Label: "Discard & quit"},
		}, "y")
		if cerr != nil {
			return cerr
		}
		if action == "d" {
			fmt.Fprintln(out, "Discarded. Nothing was written.")
			return nil
		}
		break
	}

	// Step 5: Persist atomically (never writes GHDRIVE_DEVICE_ID).
	patch := config.EnvPatch{
		Set:    map[string]string{},
		Delete: []string{"GHDRIVE_DEVICE_ID"},
	}
	if isLocal {
		patch.Set["GHDRIVE_LOCAL_STORE"] = localDir
		patch.Delete = append(patch.Delete, "GHDRIVE_REPO", "GHDRIVE_TOKEN")
	} else {
		patch.Set["GHDRIVE_REPO"] = repo
		patch.Set["GHDRIVE_TOKEN"] = token
		patch.Delete = append(patch.Delete, "GHDRIVE_LOCAL_STORE")
	}
	switch keyMode {
	case keyStorePrompt:
		patch.Delete = append(patch.Delete, "GHDRIVE_KEY", "GHDRIVE_KEY_FILE")
	case keyStoreFile:
		if err := writeSecretFile(keyFilePath, pw); err != nil {
			return err
		}
		patch.Set["GHDRIVE_KEY_FILE"] = keyFilePath
		patch.Delete = append(patch.Delete, "GHDRIVE_KEY")
	case keyStoreEnv:
		patch.Set["GHDRIVE_KEY"] = string(pw)
		patch.Delete = append(patch.Delete, "GHDRIVE_KEY_FILE")
	}
	if err := config.UpdateEnvKeys(deps.ConfigPath, patch); err != nil {
		return err
	}

	if isNewVault {
		vid, err := deps.VaultIniter(ctx, tempCfg, store, pw)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "\nInitialized vault %s\n", vid)
	} else {
		if err := deps.SyncRunner(ctx, tempCfg, store, pw); err != nil {
			return err
		}
		fmt.Fprintln(out, "\nConnected and synced existing vault.")
	}
	fmt.Fprintf(out, "Config saved to %s\n\nTry next:\n  ghdrive push ./photos photos\n  ghdrive ls\n", deps.ConfigPath)
	return nil
}

func chooseKeyStorage(p *Prompter, cfgDir string) (keyStorageMode, error) {
	keyFile := filepath.Join(cfgDir, "vault.key")
	ch, err := p.Choose("How should this device store your passphrase?", []Choice{
		{Key: "1", Label: "Prompt every time (most private — nothing saved)"},
		{Key: "2", Label: fmt.Sprintf("Save to key file (%s, mode 0600)", keyFile)},
		{Key: "3", Label: "Save inside config file (mode 0600)"},
	}, "1")
	if err != nil {
		return keyStorePrompt, err
	}
	switch ch {
	case "2":
		return keyStoreFile, nil
	case "3":
		return keyStoreEnv, nil
	default:
		return keyStorePrompt, nil
	}
}

func readValidatedPassphrase(p *Prompter, confirm bool) ([]byte, error) {
	for {
		pw, err := p.readHidden("Vault passphrase (hidden): ")
		if err != nil {
			return nil, err
		}
		if len(pw) == 0 {
			fmt.Fprintln(p.Out, "Passphrase cannot be empty. Try again.")
			continue
		}
		if !utf8.Valid(pw) {
			zeroBytes(pw)
			fmt.Fprintln(p.Out, "Passphrase contains invalid UTF-8. Try again.")
			continue
		}
		if len(pw) != len(bytes.TrimSpace(pw)) {
			fmt.Fprintln(p.Out, "warning: Passphrase contains leading or trailing whitespace.")
		}
		if confirm && len(pw) < 12 {
			fmt.Fprintln(p.Out, "tip: Passphrases of 12+ characters are recommended.")
		}
		if confirm {
			pw2, err := p.readHidden("Confirm passphrase (hidden): ")
			if err != nil {
				zeroBytes(pw)
				return nil, err
			}
			same := bytes.Equal(pw, pw2)
			zeroBytes(pw2)
			if !same {
				zeroBytes(pw)
				fmt.Fprintln(p.Out, "Passphrases do not match. Try again.")
				continue
			}
		}
		return pw, nil
	}
}

func writeSecretFile(path string, secret []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ghdrive-key-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(secret); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write([]byte{'\n'}); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func buildTempGitHubConfig(repo, token, stateDir string) (config.Config, error) {
	cfg, err := config.Load(config.LoadOptions{
		Repo:                 repo,
		Token:                token,
		Key:                  "setup-temp-unused-placeholder",
		StateDir:             stateDir,
		DisableDeviceIDWrite: true,
	})
	if err != nil {
		return config.Config{}, err
	}
	cfg.Key = config.Secret{}
	return cfg, nil
}
