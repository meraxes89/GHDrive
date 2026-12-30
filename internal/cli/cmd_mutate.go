package cli

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/spf13/cobra"
)

func newRmCmd(rc *rootContext) *cobra.Command {
	var recursive bool
	cmd := &cobra.Command{
		Use:   "rm <remote-path>",
		Short: "Delete a remote file (or directory subtree with -r) via tombstones",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lp := normalizeCLIRemoteRoot(args[0])
			if lp == "" {
				return usageErr("refusing to delete vault root; specify a concrete path")
			}
			if err := manifest.ValidateLogicalPath(lp); err != nil {
				return err
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				ctx := cmd.Context()
				if _, err := app.SyncGuarded(ctx, false); err != nil {
					return err
				}
				_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))

				all, err := app.Index.Entries().ListAll(false)
				if err != nil {
					return err
				}
				var exact *manifest.FileEntry
				var children []manifest.FileEntry
				for i := range all {
					e := all[i]
					if e.Kind == manifest.KindTombstone {
						continue
					}
					if e.Path == lp {
						ec := e
						exact = &ec
					} else if strings.HasPrefix(e.Path, lp+"/") {
						children = append(children, e)
					}
				}
				if exact == nil && len(children) == 0 {
					return notFoundErr("path %q not found", lp)
				}
				if (len(children) > 0 || (exact != nil && exact.Kind == manifest.KindDir)) && !recursive {
					return conflictErr("path %q is a directory; pass -r to delete recursively", lp)
				}

				var targets []string
				if exact != nil {
					targets = append(targets, exact.Path)
				}
				for _, c := range children {
					targets = append(targets, c.Path)
				}

				if rc.gf.dryRun {
					if rc.gf.jsonOut {
						return writeJSON(rc.streams.Out, map[string]any{"dry_run": true, "deleted": targets})
					}
					for _, t := range targets {
						fmt.Fprintf(rc.streams.Out, "[dry-run] rm %s\n", sanitizeDisplay(t))
					}
					return nil
				}

				if recursive && len(targets) > 1 {
					if err := confirmAction(rc.streams, rc.gf.yes, fmt.Sprintf("Delete %d remote entries under %q?", len(targets), lp)); err != nil {
						return err
					}
				}

				ops := make([]manifest.EventOp, 0, len(targets))
				for _, t := range targets {
					ops = append(ops, manifest.EventOp{Kind: manifest.OpDelete, Path: t})
				}
				if _, _, err := app.Manifest.CommitBatch(ctx, ops); err != nil {
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, map[string]any{"deleted": len(targets), "paths": targets})
				}
				fmt.Fprintf(rc.streams.Out, "Deleted %d entry(s)\n", len(targets))
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "Recursively delete directory contents")
	return cmd
}

func newMvCmd(rc *rootContext) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "mv <old-path> <new-path>",
		Short: "Move or rename a remote file or directory without re-uploading data",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			oldRaw, newRaw := args[0], args[1]
			oldPath := normalizeCLIRemoteRoot(oldRaw)
			newPath := normalizeCLIRemoteRoot(newRaw)
			if oldPath == "" {
				return usageErr("cannot move vault root")
			}
			if err := manifest.ValidateLogicalPath(oldPath); err != nil {
				return err
			}
			if strings.HasSuffix(newRaw, "/") && newPath != "" {
				newPath = newPath + "/" + path.Base(oldPath)
			}
			if err := manifest.ValidateLogicalPath(newPath); err != nil {
				return err
			}
			if oldPath == newPath {
				return usageErr("source and destination are identical")
			}
			if strings.HasPrefix(newPath, oldPath+"/") {
				return conflictErr("cannot move %q into its own subtree %q", oldPath, newPath)
			}

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				ctx := cmd.Context()
				if _, err := app.SyncGuarded(ctx, false); err != nil {
					return err
				}
				_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))

				all, err := app.Index.Entries().ListAll(false)
				if err != nil {
					return err
				}
				var moves []struct {
					from manifest.FileEntry
					to   string
				}
				existsDest := make(map[string]manifest.FileEntry)
				for _, e := range all {
					if e.Kind == manifest.KindTombstone {
						continue
					}
					existsDest[e.Path] = e
					if e.Path == oldPath {
						moves = append(moves, struct {
							from manifest.FileEntry
							to   string
						}{from: e, to: newPath})
					} else if strings.HasPrefix(e.Path, oldPath+"/") {
						suffix := strings.TrimPrefix(e.Path, oldPath)
						moves = append(moves, struct {
							from manifest.FileEntry
							to   string
						}{from: e, to: newPath + suffix})
					}
				}
				if len(moves) == 0 {
					return notFoundErr("source %q not found", oldPath)
				}
				for _, m := range moves {
					if _, clash := existsDest[m.to]; clash && !force {
						return conflictErr("destination %q already exists (pass --force to overwrite)", m.to)
					}
				}

				if rc.gf.dryRun {
					if rc.gf.jsonOut {
						return writeJSON(rc.streams.Out, map[string]any{"dry_run": true, "moves": len(moves)})
					}
					for _, m := range moves {
						fmt.Fprintf(rc.streams.Out, "[dry-run] mv %s -> %s\n", sanitizeDisplay(m.from.Path), sanitizeDisplay(m.to))
					}
					return nil
				}

				ops := make([]manifest.EventOp, 0, len(moves))
				for _, m := range moves {
					ops = append(ops, manifest.EventOp{
						Kind:        manifest.OpMove,
						OldPath:     m.from.Path,
						Path:        m.to,
						EntryKind:   m.from.Kind,
						Size:        m.from.Size,
						Mode:        m.from.Mode,
						ModTimeNS:   m.from.ModTimeNS,
						ContentHash: m.from.ContentHash,
						ChunkAlgo:   m.from.ChunkAlgo,
						Refs:        m.from.Refs,
					})
				}
				if _, _, err := app.Manifest.CommitBatch(ctx, ops); err != nil {
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, map[string]any{"moved": len(moves), "from": oldPath, "to": newPath})
				}
				fmt.Fprintf(rc.streams.Out, "Moved %d entry(s)\n", len(moves))
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Overwrite existing destination paths")
	return cmd
}
