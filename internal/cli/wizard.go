package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
	keyStorePrompt keyStorageMode = iota
	keyStoreFile
	keyStoreEnv
)

// RunSetupWizard executes either the First-Time Setup flow or the
// Already-Configured Lifecycle Menu.
func RunSetupWizard(ctx context.Context, deps SetupDeps) error {
	deps.fillDefaults()
	p := deps.Prompter
	warnIfInsideGitRepo(p.Out, deps.ConfigPath)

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
