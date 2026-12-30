package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/storage"
)

type stepID string

const (
	stepMode       stepID = "mode"
	stepBackend    stepID = "backend"
	stepPassphrase stepID = "passphrase"
	stepKeyStorage stepID = "key_storage"
	stepConfirm    stepID = "confirm"
	stepCommit     stepID = "commit"
	stepDone       stepID = "done"
)

type wizardState struct {
	deps       SetupDeps
	isLocal    bool
	isNewVault bool
	localDir   string
	repo       string
	token      string
	isPrivate  bool
	store      storage.BlobStore
	tempCfg    config.Config
	pw         []byte
	keyMode    keyStorageMode
}

type stepFunc func(ctx context.Context, st *wizardState) (stepID, error)

func setupStepTable() map[stepID]stepFunc {
	return map[stepID]stepFunc{
		stepMode:       runStepMode,
		stepBackend:    runStepBackend,
		stepPassphrase: runStepPassphrase,
		stepKeyStorage: runStepKeyStorage,
		stepConfirm:    runStepConfirm,
		stepCommit:     runStepCommit,
	}
}

func runFirstTimeWizard(ctx context.Context, deps SetupDeps) error {
	st := &wizardState{
		deps:      deps,
		isPrivate: true,
	}
	defer func() {
		zeroBytes(st.pw)
		if st.store != nil {
			_ = st.store.Close()
		}
	}()

	deps.Prompter.banner("GHDrive Setup", "Encrypted backups stored on GitHub Releases. Press Esc or Ctrl+C to cancel.")
	table := setupStepTable()
	cur := stepMode
	for cur != stepDone {
		fn, ok := table[cur]
		if !ok {
			return fmt.Errorf("unknown wizard step %q", cur)
		}
		next, err := fn(ctx, st)
		if err != nil {
			return err
		}
		cur = next
	}
	return nil
}

func runStepMode(_ context.Context, st *wizardState) (stepID, error) {
	p := st.deps.Prompter
	p.step("Step 1 of 4 — Choose setup mode")
	modeStr, err := p.Choose("How would you like to set up GHDrive?", []Choice{
		{Key: "1", Label: "Try GHDrive locally (offline sandbox, no GitHub needed)"},
		{Key: "2", Label: "Set up a NEW encrypted GitHub vault (first device)"},
		{Key: "3", Label: "Connect a SECOND device to an existing vault"},
		{Key: "q", Label: "Quit"},
	}, "2")
	if err != nil {
		return stepDone, err
	}
	if modeStr == "q" {
		return stepDone, nil
	}
	st.isLocal = modeStr == "1"
	st.isNewVault = modeStr == "2"
	return stepBackend, nil
}

func runStepBackend(ctx context.Context, st *wizardState) (stepID, error) {
	p := st.deps.Prompter
	p.step("Step 2 of 4 — Storage backend")

	if st.isLocal {
		defDir := filepath.Join(filepath.Dir(st.deps.ConfigPath), "sandbox-store")
		localDir, err := p.Input("Local sandbox folder", defDir)
		if err != nil {
			return stepDone, err
		}
		absDir, err := filepath.Abs(localDir)
		if err != nil {
			return stepDone, err
		}
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return stepDone, fmt.Errorf("cannot create sandbox folder: %w", err)
		}
		cfg := config.Config{
			Repo:       "local/sandbox",
			Owner:      "local",
			RepoName:   "sandbox",
			LocalStore: absDir,
			StateDir:   st.deps.StateDir,
		}
		store, err := st.deps.StoreFactory(cfg)
		if err != nil {
			return stepDone, err
		}
		vols, _ := store.ListVolumes(ctx, "meta-")
		hasVault := false
		for _, v := range vols {
			if v.Tag == manifest.VaultTag {
				hasVault = true
				break
			}
		}
		st.localDir = absDir
		st.tempCfg = cfg
		st.store = store
		st.isNewVault = !hasVault
		return stepPassphrase, nil
	}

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
				st.repo,
				"alice/my-backup",
				validateRepoSlug,
			)
			if rerr != nil {
				return stepDone, rerr
			}
			st.repo = candRepo
			needRepo = false
		}

		if needToken {
			tokBytes, terr := p.readHiddenWithDesc(
				"GitHub token (hidden)",
				"Paste your token and press Enter — characters are hidden/masked.",
				"github_pat_...",
			)
			if terr != nil {
				return stepDone, terr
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

		candCfg, err := buildTempGitHubConfig(st.repo, curTok, st.deps.StateDir)
		if err != nil {
			p.errorCard("Invalid configuration", err.Error())
			needRepo = true
			continue
		}
		candStore, err := st.deps.StoreFactory(candCfg)
		if err != nil {
			p.errorCard("Error creating GitHub client", err.Error())
			needRepo = true
			continue
		}

		askRecovery := func(headline, hint string) (abort bool, recErr error) {
			p.errorCard(headline, hint)
			act, cerr := p.Choose("What would you like to do?", []Choice{
				{Key: "r", Label: "Retry connection with the same details"},
				{Key: "e", Label: "Edit repository (" + st.repo + ")"},
				{Key: "t", Label: "Edit GitHub token"},
				{Key: "q", Label: "Quit setup (nothing written)"},
			}, "r")
			if cerr != nil {
				return false, cerr
			}
			switch act {
			case "e":
				needRepo = true
			case "t":
				needToken = true
			case "q":
				return true, nil
			}
			return false, nil
		}

		if gh, ok := candStore.(*storage.GitHubReleaseStore); ok {
			info, ierr := gh.InspectRepo(ctx)
			if ierr != nil {
				_ = candStore.Close()
				headline, hint := ClassifyAccessError(ierr)
				if abort, rerr := askRecovery(headline, hint); rerr != nil {
					return stepDone, rerr
				} else if abort {
					return stepDone, ErrSetupAborted
				}
				continue
			}
			if info.Archived {
				_ = candStore.Close()
				if abort, rerr := askRecovery("Repository is archived (read-only)", "Pick an active repository."); rerr != nil {
					return stepDone, rerr
				} else if abort {
					return stepDone, ErrSetupAborted
				}
				continue
			}
			if !info.CanPush {
				_ = candStore.Close()
				if abort, rerr := askRecovery("Token lacks write permission", "Enable Contents: Read and write on this repository and try again."); rerr != nil {
					return stepDone, rerr
				} else if abort {
					return stepDone, ErrSetupAborted
				}
				continue
			}
			st.isPrivate = info.Private
			if !info.Private && st.isNewVault {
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
			if abort, rerr := askRecovery(headline, hint); rerr != nil {
				return stepDone, rerr
			} else if abort {
				return stepDone, ErrSetupAborted
			}
			continue
		}

		vols, lerr := candStore.ListVolumes(ctx, "meta-")
		if lerr != nil {
			_ = candStore.Close()
			headline, hint := ClassifyAccessError(lerr)
			if abort, rerr := askRecovery(headline, hint); rerr != nil {
				return stepDone, rerr
			} else if abort {
				return stepDone, ErrSetupAborted
			}
			continue
		}
		hasVault := false
		for _, v := range vols {
			if v.Tag == manifest.VaultTag {
				hasVault = true
				break
			}
		}
		if st.isNewVault && hasVault {
			pivot, perr := p.Confirm("A vault already exists in this repo. Connect as a second device instead?", true)
			if perr != nil {
				_ = candStore.Close()
				return stepDone, perr
			}
			if !pivot {
				_ = candStore.Close()
				needRepo = true
				continue
			}
			st.isNewVault = false
		} else if !st.isNewVault && !hasVault {
			pivot, perr := p.Confirm("No vault found in this repo. Initialize a NEW vault here?", false)
			if perr != nil {
				_ = candStore.Close()
				return stepDone, perr
			}
			if !pivot {
				_ = candStore.Close()
				needRepo = true
				continue
			}
			st.isNewVault = true
		}

		st.token = curTok
		st.tempCfg = candCfg
		st.store = candStore
		p.success("Connected to " + st.repo)
		return stepPassphrase, nil
	}
}

func runStepPassphrase(ctx context.Context, st *wizardState) (stepID, error) {
	p := st.deps.Prompter
	p.step("Step 3 of 4 — Encryption passphrase")
	for {
		pw, err := readValidatedPassphrase(p, st.isNewVault)
		if err != nil {
			return stepDone, err
		}
		if st.isNewVault {
			st.pw = pw
			p.note("Save this passphrase in a password manager — there is no recovery if lost.")
			return stepKeyStorage, nil
		}
		p.note("Verifying passphrase against vault...")
		if verr := st.deps.VaultVerifier(ctx, st.store, pw); verr != nil {
			zeroBytes(pw)
			if errors.Is(verr, crypto.ErrAuthFailed) {
				p.errorCard("Wrong passphrase for this vault", "Please try again.")
				continue
			}
			return stepDone, verr
		}
		st.pw = pw
		p.success("Passphrase verified.")
		return stepKeyStorage, nil
	}
}

func runStepKeyStorage(_ context.Context, st *wizardState) (stepID, error) {
	mode, err := chooseKeyStorage(st.deps.Prompter, filepath.Dir(st.deps.ConfigPath))
	if err != nil {
		return stepDone, err
	}
	st.keyMode = mode
	return stepConfirm, nil
}

func runStepConfirm(_ context.Context, st *wizardState) (stepID, error) {
	p := st.deps.Prompter
	p.step("Step 4 of 4 — Review & save")
	keyFilePath := filepath.Join(filepath.Dir(st.deps.ConfigPath), "vault.key")

	var rows [][2]string
	rows = append(rows, [2]string{"Config file", st.deps.ConfigPath + " (mode 0600)"})
	if st.isLocal {
		rows = append(rows, [2]string{"Backend", "Local sandbox (" + st.localDir + ")"})
	} else {
		vis := "private"
		if !st.isPrivate {
			vis = "PUBLIC"
		}
		rows = append(rows, [2]string{"Backend", fmt.Sprintf("GitHub Releases (%s, %s)", st.repo, vis)})
		rows = append(rows, [2]string{"Token", maskToken(st.token) + " (verified)"})
	}
	switch st.keyMode {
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
		return stepDone, cerr
	}
	if action == "d" {
		p.note("Discarded. Nothing was written.")
		return stepDone, nil
	}
	return stepCommit, nil
}

func runStepCommit(ctx context.Context, st *wizardState) (stepID, error) {
	p := st.deps.Prompter
	keyFilePath := filepath.Join(filepath.Dir(st.deps.ConfigPath), "vault.key")
	patch := config.EnvPatch{
		Set:    map[string]string{},
		Delete: []string{"GHDRIVE_DEVICE_ID"},
	}
	if st.isLocal {
		patch.Set["GHDRIVE_LOCAL_STORE"] = st.localDir
		patch.Delete = append(patch.Delete, "GHDRIVE_REPO", "GHDRIVE_TOKEN")
	} else {
		patch.Set["GHDRIVE_REPO"] = st.repo
		patch.Set["GHDRIVE_TOKEN"] = st.token
		patch.Delete = append(patch.Delete, "GHDRIVE_LOCAL_STORE")
	}
	switch st.keyMode {
	case keyStorePrompt:
		patch.Delete = append(patch.Delete, "GHDRIVE_KEY", "GHDRIVE_KEY_FILE")
	case keyStoreFile:
		if err := writeSecretFile(keyFilePath, st.pw); err != nil {
			return stepDone, err
		}
		patch.Set["GHDRIVE_KEY_FILE"] = keyFilePath
		patch.Delete = append(patch.Delete, "GHDRIVE_KEY")
	case keyStoreEnv:
		patch.Set["GHDRIVE_KEY"] = string(st.pw)
		patch.Delete = append(patch.Delete, "GHDRIVE_KEY_FILE")
	}
	if err := config.UpdateEnvKeys(st.deps.ConfigPath, patch); err != nil {
		return stepDone, err
	}

	if st.isNewVault {
		vid, err := st.deps.VaultIniter(ctx, st.tempCfg, st.store, st.pw)
		if err != nil {
			return stepDone, err
		}
		p.success("Initialized vault " + vid)
	} else {
		if err := st.deps.SyncRunner(ctx, st.tempCfg, st.store, st.pw); err != nil {
			return stepDone, err
		}
		p.success("Connected and synced existing vault.")
	}
	fmt.Fprintf(p.Out, "Config saved to %s\n\nTry next:\n  ghdrive push ./photos photos\n  ghdrive ls\n", st.deps.ConfigPath)
	return stepDone, nil
}
