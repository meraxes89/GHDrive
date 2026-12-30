package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/meraxes89/GHDrive/internal/config"
)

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
