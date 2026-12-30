package cli

import (
	"fmt"
	"runtime"

	"github.com/meraxes89/GHDrive/internal/storage"
	"github.com/spf13/cobra"
)

func newDoctorCmd(rc *rootContext) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose local environment, SQLite index, and optional remote access",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: rc.gf.localStore != "",
				NeedKey:    false,
				ReadOnlyDB: true,
			}, func(app *App) error {
				report := map[string]any{
					"version":   BuildInfo().Version,
					"go":        runtime.Version(),
					"os_arch":   runtime.GOOS + "/" + runtime.GOARCH,
					"device_id": app.Config.DeviceID,
					"state_dir": app.StateDir,
					"cache_dir": app.CacheDir,
				}
				if app.Index != nil {
					if pending, err := app.Index.Outbox().HasPending(); err == nil {
						report["pending_outbox"] = pending
					}
					if q, err := app.Index.Quarantine().List(); err == nil {
						report["quarantined_events"] = len(q)
					}
					if c, err := app.Index.Entries().ValidateTreeConflicts(); err == nil {
						report["tree_conflicts"] = len(c)
					}
					if vid, ok, err := app.Index.GetState("vault_id"); err == nil && ok {
						report["vault_id"] = vid
					}
				}
				if app.Store != nil {
					if err := app.Store.VerifyAccess(cmd.Context()); err != nil {
						report["remote_access"] = err.Error()
					} else {
						report["remote_access"] = "ok"
					}
				} else if app.Config.Repo != "" && !app.Config.Token.IsEmpty() {
					gh, gerr := storage.NewGitHubReleaseStore(app.Config, storage.GitHubOptions{
						Logger: rc.logger,
					})
					if gerr != nil {
						report["remote_access"] = gerr.Error()
					} else {
						defer gh.Close()
						if err := gh.VerifyAccess(cmd.Context()); err != nil {
							report["remote_access"] = err.Error()
						} else {
							report["remote_access"] = "ok"
						}
					}
				} else {
					report["remote_access"] = "skipped"
				}

				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, report)
				}
				for k, v := range report {
					fmt.Fprintf(rc.streams.Out, "%-20s %v\n", k+":", v)
				}
				return nil
			})
		},
	}
}
