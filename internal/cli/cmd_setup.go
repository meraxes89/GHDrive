package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/spf13/cobra"
)

func newSetupCmd(rc *rootContext) *cobra.Command {
	var (
		show        bool
		printPath   bool
		rotateToken bool
		tokenStdin  bool
	)

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Interactive setup wizard and config manager (rclone-style)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath, err := resolveSetupConfigPath(rc.gf.envFile)
			if err != nil {
				return err
			}

			if printPath {
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, map[string]string{"config_path": cfgPath})
				}
				fmt.Fprintln(rc.streams.Out, cfgPath)
				return nil
			}

			if show {
				return runSetupShow(rc, cfgPath)
			}

			if rotateToken {
				if tokenStdin {
					return runRotateTokenStdin(cmd, rc, cfgPath)
				}
				if rc.gf.jsonOut || !rc.streams.IsTTYIn {
					return usageErr("interactive --rotate-token requires a TTY (or pass --token-stdin)")
				}
				vals, err := config.ParseDotEnv(cfgPath)
				if err != nil {
					return err
				}
				return rotateTokenInteractive(cmd.Context(), SetupDeps{
					Prompter: &Prompter{
						In:      rc.streams.In,
						Out:     rc.streams.Err,
						InFD:    rc.streams.InFD,
						IsTTYIn: rc.streams.IsTTYIn,
						tui:     maybeTUIPrompter(rc.streams),
					},
					Streams:    rc.streams,
					ConfigPath: cfgPath,
					StateDir:   rc.gf.stateDir,
				}, vals["GHDRIVE_REPO"])
			}

			// Interactive wizard refuses non-TTY or --json (Exit 2).
			if rc.gf.jsonOut {
				return usageErr("ghdrive setup is interactive and cannot be run with --json (use --show --json or --path --json)")
			}
			if !rc.streams.IsTTYIn {
				return usageErr("ghdrive setup requires an interactive terminal (use --show, --path, or 'ghdrive init' for scripts)")
			}

			return RunSetupWizard(cmd.Context(), SetupDeps{
				Prompter: &Prompter{
					In:      rc.streams.In,
					Out:     rc.streams.Err,
					InFD:    rc.streams.InFD,
					IsTTYIn: rc.streams.IsTTYIn,
					tui:     maybeTUIPrompter(rc.streams),
				},
				Streams:    rc.streams,
				ConfigPath: cfgPath,
				StateDir:   rc.gf.stateDir,
			})
		},
	}

	f := cmd.Flags()
	f.BoolVar(&show, "show", false, "Print redacted config summary")
	f.BoolVar(&printPath, "path", false, "Print active or default config file path")
	f.BoolVar(&rotateToken, "rotate-token", false, "Verify and update GHDRIVE_TOKEN only")
	f.BoolVar(&tokenStdin, "token-stdin", false, "Read replacement token from stdin (with --rotate-token)")
	return cmd
}

func maybeTUIPrompter(streams IOStreams) *tuiPrompter {
	if !streams.IsTTYIn || os.Getenv("TERM") == "dumb" {
		return nil
	}
	return newTUIPrompter(streams.Err, streams.InFD)
}

func resolveSetupConfigPath(explicitEnv string) (string, error) {
	if explicitEnv != "" {
		return explicitEnv, nil
	}
	if _, err := os.Stat(config.DefaultEnvFile); err == nil {
		return config.DefaultEnvFile, nil
	}
	return config.DefaultConfigFilePath()
}

func runSetupShow(rc *rootContext, cfgPath string) error {
	vals, err := config.ParseDotEnv(cfgPath)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	keyMode := "prompt"
	if vals["GHDRIVE_KEY_FILE"] != "" {
		keyMode = "file"
	} else if vals["GHDRIVE_KEY"] != "" {
		keyMode = "env"
	}

	summary := map[string]any{
		"config_path": cfgPath,
		"exists":      exists,
		"repo":        vals["GHDRIVE_REPO"],
		"local_store": vals["GHDRIVE_LOCAL_STORE"],
		"token_set":   vals["GHDRIVE_TOKEN"] != "",
		"token_mask":  maskToken(vals["GHDRIVE_TOKEN"]),
		"key_mode":    keyMode,
	}
	if rc.gf.jsonOut {
		return writeJSON(rc.streams.Out, summary)
	}
	if !exists {
		fmt.Fprintf(rc.streams.Out, "No config file found at %s (run 'ghdrive setup').\n", cfgPath)
		return nil
	}
	fmt.Fprintf(rc.streams.Out, "Config path: %s\n", cfgPath)
	if ls := vals["GHDRIVE_LOCAL_STORE"]; ls != "" {
		fmt.Fprintf(rc.streams.Out, "Backend:     local sandbox (%s)\n", ls)
	} else {
		fmt.Fprintf(rc.streams.Out, "Repo:        %s\n", vals["GHDRIVE_REPO"])
		fmt.Fprintf(rc.streams.Out, "Token:       %s\n", maskToken(vals["GHDRIVE_TOKEN"]))
	}
	fmt.Fprintf(rc.streams.Out, "Key mode:    %s\n", keyMode)
	return nil
}

func runRotateTokenStdin(cmd *cobra.Command, rc *rootContext, cfgPath string) error {
	vals, err := config.ParseDotEnv(cfgPath)
	if err != nil {
		return err
	}
	repo := vals["GHDRIVE_REPO"]
	if repo == "" {
		return usageErr("no GHDRIVE_REPO found in %s", cfgPath)
	}
	raw, err := io.ReadAll(io.LimitReader(rc.streams.In, 8192))
	if err != nil {
		return err
	}
	tok := strings.TrimSpace(string(raw))
	zeroBytes(raw)
	if tok == "" {
		return usageErr("empty token on stdin")
	}
	cfg, err := buildTempGitHubConfig(repo, tok, rc.gf.stateDir)
	if err != nil {
		return err
	}
	store, err := storage.NewGitHubReleaseStore(cfg, storage.GitHubOptions{})
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.VerifyAccess(cmd.Context()); err != nil {
		return err
	}
	if err := config.UpdateEnvKeys(cfgPath, config.EnvPatch{
		Set: map[string]string{"GHDRIVE_TOKEN": tok},
	}); err != nil {
		return err
	}
	if rc.gf.jsonOut {
		return writeJSON(rc.streams.Out, map[string]any{
			"config_path": cfgPath,
			"token_mask":  maskToken(tok),
			"updated":     true,
		})
	}
	fmt.Fprintf(rc.streams.Out, "Updated GHDRIVE_TOKEN in %s (%s)\n", cfgPath, maskToken(tok))
	return nil
}
