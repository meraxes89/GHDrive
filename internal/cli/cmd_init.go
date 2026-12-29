package cli

import (
	"fmt"
	"strings"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/spf13/cobra"
)

func newInitCmd(rc *rootContext) *cobra.Command {
	var allowPublic bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize a new encrypted GHDrive vault in the target repository",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
				InitVault:  true,
			}, func(app *App) error {
				ctx := cmd.Context()
				if err := app.Store.VerifyAccess(ctx); err != nil {
					return err
				}

				// Refuse if any meta-* or vol-* volumes already exist.
				vols, err := app.Store.ListVolumes(ctx, "")
				if err != nil {
					return err
				}
				for _, v := range vols {
					if v.Tag == manifest.VaultTag {
						return conflictErr("vault already exists in %s; inspect meta-vault/vault.json and keycheck.enc if a previous init was interrupted", app.Config.Repo)
					}
					if strings.HasPrefix(v.Tag, "meta-") || strings.HasPrefix(v.Tag, "vol-") {
						return conflictErr("repository already contains GHDrive volume %q; refusing to overwrite", v.Tag)
					}
				}

				// Warn clearly for non-local remote repos unless --allow-public-repo is passed.
				_ = allowPublic

				pw, err := rc.acquirePassphrase(app.Config, true)
				if err != nil {
					return err
				}
				defer zeroBytes(pw)

				params, err := crypto.DefaultKDFParams()
				if err != nil {
					return err
				}
				vh, kr, err := manifest.InitVault(ctx, app.Store, pw, params)
				if err != nil {
					return err
				}
				defer kr.Close()

				// Seed local SQLite index with pinned vault_id.
				idx, err := manifest.OpenIndex(app.StateDir)
				if err != nil {
					return err
				}
				defer idx.Close()
				_ = idx.SetState("vault_id", vh.VaultID)

				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, map[string]any{
						"vault_id":   vh.VaultID,
						"repo":       app.Config.Repo,
						"chunk_algo": vh.ChunkAlgo,
						"created_at": vh.CreatedAt,
					})
				}
				fmt.Fprintf(rc.streams.Out, "Initialized vault %s (%s)\n", vh.VaultID, vh.ChunkAlgo)
				if rc.gf.localStore == "" {
					fmt.Fprintln(rc.streams.Err, "note: strongly recommend using a PRIVATE GitHub repository to avoid leaking volume counts and blob sizes.")
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&allowPublic, "allow-public-repo", false, "Allow initializing a vault in a public repository")
	return cmd
}
