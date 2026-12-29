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

// Prompter handles interactive prompts. When tui is set (real TTY), prompts
// render via charmbracelet/huh + lipgloss; otherwise they use raw FD reads
// without mixing a bufio.Reader ahead of term.ReadPassword calls.
type Prompter struct {
	In         io.Reader
	Out        io.Writer
	InFD       int
	IsTTYIn    bool
	ReadSecret func(prompt string) ([]byte, error)
	tui        *tuiPrompter
}

func (p *Prompter) banner(title, subtitle string) {
	if p.tui != nil {
		p.tui.Banner(title, subtitle)
		return
	}
	fmt.Fprintf(p.Out, "\n%s\n", title)
	if subtitle != "" {
		fmt.Fprintf(p.Out, "%s\n", subtitle)
	}
}

func (p *Prompter) step(label string) {
	if p.tui != nil {
		p.tui.Step(label)
		return
	}
	fmt.Fprintf(p.Out, "\n%s\n", label)
}

func (p *Prompter) note(text string) {
	if p.tui != nil {
		p.tui.Note(text)
		return
	}
	fmt.Fprintln(p.Out, text)
}

func (p *Prompter) success(text string) {
	if p.tui != nil {
		p.tui.Success(text)
		return
	}
	fmt.Fprintln(p.Out, text)
}

func (p *Prompter) warning(text string) {
	if p.tui != nil {
		p.tui.Warning(text)
		return
	}
	fmt.Fprintf(p.Out, "warning: %s\n", text)
}

func (p *Prompter) errorCard(headline, hint string) {
	if p.tui != nil {
		p.tui.ErrorCard(headline, hint)
		return
	}
	fmt.Fprintln(p.Out, headline)
	if hint != "" {
		fmt.Fprintln(p.Out, hint)
	}
}

func (p *Prompter) summaryCard(title string, rows [][2]string) {
	if p.tui != nil {
		p.tui.SummaryCard(title, rows)
		return
	}
	fmt.Fprintf(p.Out, "\n%s:\n", title)
	maxK := 0
	for _, r := range rows {
		if len(r[0]) > maxK {
			maxK = len(r[0])
		}
	}
	for _, r := range rows {
		fmt.Fprintf(p.Out, "  %-*s  %s\n", maxK, r[0]+":", r[1])
	}
}

func validateRepoSlug(s string) error {
	s = strings.TrimSpace(s)
	owner, name, ok := strings.Cut(s, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || strings.ContainsAny(s, " \t\r\n") {
		return errors.New("enter owner/name (example: alice/my-backup)")
	}
	return nil
}

func (p *Prompter) inputValidated(prompt, desc, defaultVal, placeholder string, validate func(string) error) (string, error) {
	if p.tui != nil {
		return p.tui.Input(prompt, desc, defaultVal, placeholder, validate)
	}
	for {
		val, err := p.Input(prompt, defaultVal)
		if err != nil {
			return "", err
		}
		if validate != nil {
			if verr := validate(val); verr != nil {
				fmt.Fprintf(p.Out, "Invalid input: %v\n", verr)
				continue
			}
		}
		return val, nil
	}
}

func (p *Prompter) readHiddenWithDesc(prompt, desc, placeholder string) ([]byte, error) {
	if p.tui != nil && p.ReadSecret == nil {
		return p.tui.Password(prompt, desc, placeholder, nil)
	}
	return p.readHidden(prompt)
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
	if p.tui != nil {
		return p.tui.Input(prompt, "", defaultVal, "", nil)
	}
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
	if p.tui != nil {
		return p.tui.Confirm(prompt, defaultYes)
	}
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
	if p.tui != nil {
		return p.tui.Choose(prompt, options, defaultKey)
	}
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
			stateDir := cfg.RepoStateDir()
			idx, err := manifest.OpenIndex(stateDir)
			if err != nil {
				return err
			}
			defer idx.Close()
			_ = idx.SetState("vault_id", vh.VaultID)
			mgr := &manifest.Manager{
				Store:          store,
				Keyring:        kr,
				Index:          idx,
				StateDir:       stateDir,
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
	var err error
	if _, statErr := os.Stat(deps.ConfigPath); statErr == nil {
		err = runLifecycleMenu(ctx, deps)
	} else {
		err = runFirstTimeWizard(ctx, deps)
	}
	if errors.Is(err, ErrSetupAborted) {
		p.note("Setup cancelled — nothing was written.")
		return nil
	}
	return err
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
	if repo == "" {
		return usageErr("no GHDRIVE_REPO configured in %s", deps.ConfigPath)
	}
	for {
		tok, err := p.readHiddenWithDesc(
			"New GitHub token (hidden)",
			"Paste your replacement token and press Enter — characters are masked.",
			"github_pat_...",
		)
		if err != nil {
			return err
		}
		tokStr := strings.TrimSpace(string(tok))
		zeroBytes(tok)
		if tokStr == "" {
			p.warning("Token cannot be empty. Try again.")
			continue
		}
		cfg, err := buildTempGitHubConfig(repo, tokStr, deps.StateDir)
		if err != nil {
			p.errorCard("Invalid configuration", err.Error())
			continue
		}
		store, err := deps.StoreFactory(cfg)
		if err != nil {
			p.errorCard("Error creating client", err.Error())
			continue
		}
		verr := store.VerifyAccess(ctx)
		_ = store.Close()
		if verr != nil {
			headline, hint := ClassifyAccessError(verr)
			p.errorCard(headline, hint)
			continue
		}
		if err := config.UpdateEnvKeys(deps.ConfigPath, config.EnvPatch{
			Set: map[string]string{"GHDRIVE_TOKEN": tokStr},
		}); err != nil {
			return err
		}
		p.success(fmt.Sprintf("Updated GHDRIVE_TOKEN in %s (%s, verified)", deps.ConfigPath, maskToken(tokStr)))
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

	p.banner("GHDrive Setup", "Encrypted backups stored on GitHub Releases. Press Esc or Ctrl+C to cancel.")
	p.step("Step 1 of 4 — Choose setup mode")
	modeStr, err := p.Choose("How would you like to set up GHDrive?", []Choice{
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
	p.step("Step 2 of 4 — Storage backend")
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
		p.note("Fine-grained GitHub token steps:")
		p.note("  1) GitHub -> Settings -> Developer settings -> Fine-grained tokens")
		p.note("  2) Repository access: Only select repositories -> pick a private repo")
		p.note("  3) Repository permissions: Contents = Read and write")

		needRepo := true
		needToken := true
		var curTok string

		for {
			if needRepo {
				candRepo, rerr := p.inputValidated(
					"GitHub repository (owner/name)",
					"Example: alice/my-backup",
					repo,
					"alice/my-backup",
					validateRepoSlug,
				)
				if rerr != nil {
					return rerr
				}
				repo = candRepo
				needRepo = false
			}

			if needToken {
				tokBytes, terr := p.readHiddenWithDesc(
					"GitHub token (hidden)",
					"Paste your token and press Enter — characters are hidden/masked.",
					"github_pat_...",
				)
				if terr != nil {
					return terr
				}
				tok := strings.TrimSpace(string(tokBytes))
				zeroBytes(tokBytes)
				if tok == "" {
					p.warning("Token cannot be empty. Try again.")
					continue
				}
				curTok = tok
				needToken = false
			}

			candCfg, err := buildTempGitHubConfig(repo, curTok, deps.StateDir)
			if err != nil {
				p.errorCard("Invalid configuration", err.Error())
				needRepo = true
				continue
			}
			candStore, err := deps.StoreFactory(candCfg)
			if err != nil {
				p.errorCard("Error creating GitHub client", err.Error())
				needRepo = true
				continue
			}

			// Helper for recovery choice menu after a connection/access error.
			askRecovery := func(headline, hint string) (retry bool, abort bool, recErr error) {
				p.errorCard(headline, hint)
				act, cerr := p.Choose("What would you like to do?", []Choice{
					{Key: "r", Label: "Retry connection with the same details"},
					{Key: "e", Label: "Edit repository (" + repo + ")"},
					{Key: "t", Label: "Edit GitHub token"},
					{Key: "q", Label: "Quit setup (nothing written)"},
				}, "r")
				if cerr != nil {
					return false, false, cerr
				}
				switch act {
				case "e":
					needRepo = true
					return true, false, nil
				case "t":
					needToken = true
					return true, false, nil
				case "q":
					return false, true, nil
				default:
					return true, false, nil
				}
			}

			// Inspect repo visibility & permissions when using GitHubReleaseStore.
			if gh, ok := candStore.(*storage.GitHubReleaseStore); ok {
				info, ierr := gh.InspectRepo(ctx)
				if ierr != nil {
					_ = candStore.Close()
					headline, hint := ClassifyAccessError(ierr)
					retry, abort, rerr := askRecovery(headline, hint)
					if rerr != nil {
						return rerr
					}
					if abort {
						return ErrSetupAborted
					}
					if retry {
						continue
					}
				}
				if info.Archived {
					_ = candStore.Close()
					retry, abort, rerr := askRecovery("Repository is archived (read-only)", "Pick an active repository.")
					if rerr != nil {
						return rerr
					}
					if abort {
						return ErrSetupAborted
					}
					if retry {
						continue
					}
				}
				if !info.CanPush {
					_ = candStore.Close()
					retry, abort, rerr := askRecovery("Token lacks write permission", "Enable Contents: Read and write on this repository and try again.")
					if rerr != nil {
						return rerr
					}
					if abort {
						return ErrSetupAborted
					}
					if retry {
						continue
					}
				}
				isPrivate = info.Private
				if !info.Private && isNewVault {
					p.warning("This repository is PUBLIC (volume counts & blob sizes will be visible).")
					ans, _ := p.Input("Press Enter to re-check after making private, or type 'public' to continue", "")
					if !strings.EqualFold(ans, "public") {
						_ = candStore.Close()
						continue
					}
				}
			} else if verr := candStore.VerifyAccess(ctx); verr != nil {
				_ = candStore.Close()
				headline, hint := ClassifyAccessError(verr)
				retry, abort, rerr := askRecovery(headline, hint)
				if rerr != nil {
					return rerr
				}
				if abort {
					return ErrSetupAborted
				}
				if retry {
					continue
				}
			}

			// Smart Mode 2 <-> Mode 3 vault-existence pivot.
			vols, lerr := candStore.ListVolumes(ctx, "meta-")
			if lerr != nil {
				_ = candStore.Close()
				headline, hint := ClassifyAccessError(lerr)
				retry, abort, rerr := askRecovery(headline, hint)
				if rerr != nil {
					return rerr
				}
				if abort {
					return ErrSetupAborted
				}
				if retry {
					continue
				}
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
					needRepo = true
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
					needRepo = true
					continue
				}
				isNewVault = true
			}

			token = curTok
			tempCfg = candCfg
			store = candStore
			p.success("Connected to " + repo)
			break
		}
	}

	// Step 3: Passphrase (in-memory verify for existing vault BEFORE writing any file!).
	p.step("Step 3 of 4 — Encryption passphrase")
	var pw []byte
	defer zeroBytes(pw)
	for {
		pw, err = readValidatedPassphrase(p, isNewVault)
		if err != nil {
			return err
		}
		if isNewVault {
			p.note("Save this passphrase in a password manager — there is no recovery if lost.")
			break
		}
		p.note("Verifying passphrase against vault...")
		if verr := deps.VaultVerifier(ctx, store, pw); verr != nil {
			zeroBytes(pw)
			if errors.Is(verr, crypto.ErrAuthFailed) {
				p.errorCard("Wrong passphrase for this vault", "Please try again.")
				continue
			}
			return verr
		}
		p.success("Passphrase verified.")
		break
	}

	keyMode, err := chooseKeyStorage(p, filepath.Dir(deps.ConfigPath))
	if err != nil {
		return err
	}

	// Step 4: Redacted summary & confirm before writing anything.
	p.step("Step 4 of 4 — Review & save")
	keyFilePath := filepath.Join(filepath.Dir(deps.ConfigPath), "vault.key")
	for {
		var rows [][2]string
		rows = append(rows, [2]string{"Config file", deps.ConfigPath + " (mode 0600)"})
		if isLocal {
			rows = append(rows, [2]string{"Backend", "Local sandbox (" + localDir + ")"})
		} else {
			vis := "private"
			if !isPrivate {
				vis = "PUBLIC"
			}
			rows = append(rows, [2]string{"Backend", fmt.Sprintf("GitHub Releases (%s, %s)", repo, vis)})
			rows = append(rows, [2]string{"Token", maskToken(token) + " (verified)"})
		}
		switch keyMode {
		case keyStorePrompt:
			rows = append(rows, [2]string{"Passphrase", "prompt every time (not saved)"})
		case keyStoreFile:
			rows = append(rows, [2]string{"Passphrase", fmt.Sprintf("key file (%s, mode 0600)", keyFilePath)})
		case keyStoreEnv:
			rows = append(rows, [2]string{"Passphrase", "stored in config file (mode 0600)"})
		}
		rows = append(rows, [2]string{"Device ID", "auto-generated per device (not saved in config)"})
		p.summaryCard("Summary", rows)

		action, cerr := p.Choose("Save this configuration?", []Choice{
			{Key: "y", Label: "Save & finish"},
			{Key: "d", Label: "Discard & quit"},
		}, "y")
		if cerr != nil {
			return cerr
		}
		if action == "d" {
			p.note("Discarded. Nothing was written.")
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
		p.success("Initialized vault " + vid)
	} else {
		if err := deps.SyncRunner(ctx, tempCfg, store, pw); err != nil {
			return err
		}
		p.success("Connected and synced existing vault.")
	}
	fmt.Fprintf(p.Out, "Config saved to %s\n\nTry next:\n  ghdrive push ./photos photos\n  ghdrive ls\n", deps.ConfigPath)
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
		pw, err := p.readHiddenWithDesc(
			"Vault passphrase (hidden)",
			"Used to encrypt and decrypt your files locally. Characters are masked.",
			"Enter passphrase",
		)
		if err != nil {
			return nil, err
		}
		if len(pw) == 0 {
			p.warning("Passphrase cannot be empty. Try again.")
			continue
		}
		if !utf8.Valid(pw) {
			zeroBytes(pw)
			p.warning("Passphrase contains invalid UTF-8. Try again.")
			continue
		}
		if len(pw) != len(bytes.TrimSpace(pw)) {
			p.warning("Passphrase contains leading or trailing whitespace.")
		}
		if confirm && len(pw) < 12 {
			p.note("tip: Passphrases of 12+ characters are recommended.")
		}
		if confirm {
			pw2, err := p.readHiddenWithDesc(
				"Confirm passphrase (hidden)",
				"Re-enter the same passphrase to confirm.",
				"Confirm passphrase",
			)
			if err != nil {
				zeroBytes(pw)
				return nil, err
			}
			same := bytes.Equal(pw, pw2)
			zeroBytes(pw2)
			if !same {
				zeroBytes(pw)
				p.warning("Passphrases do not match. Try again.")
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
