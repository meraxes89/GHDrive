package cli

import (
	"fmt"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/spf13/cobra"
)

func newSyncCmd(rc *rootContext) *cobra.Command {
	var recoverOutbox bool
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Pull remote manifest state, guard offline outbox, and push pending events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				ph := rc.startSilentJSONSafeProgress(false)
				sr, err := app.SyncGuardedWithOptions(cmd.Context(), recoverOutbox, manifest.SyncOptions{
					OnProgress: ph.OnSyncProgress,
				})
				ph.Close()
				if err != nil {
					return err
				}
				_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, sr)
				}
				fmt.Fprintf(rc.streams.Out, "Synced: snapshots=%d applied=%d pushed=%d quarantined=%d conflicts=%d\n",
					sr.SnapshotsMerged, sr.EventsApplied, sr.EventsPushed, sr.Quarantined, len(sr.Conflicts))
				if sr.EventsApplied >= 100 && rc.streams.IsTTYErr && !rc.gf.quiet {
					fmt.Fprintf(rc.streams.Err, "Tip: run 'ghdrive compact' to collapse %d events into 1 snapshot for faster future syncs.\n", sr.EventsApplied)
				}
				for _, w := range sr.Warnings {
					fmt.Fprintf(rc.streams.Err, "warning: %s\n", w)
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&recoverOutbox, "recover-outbox", false, "Replace un-uploaded retired outbox seq with OpNoop")
	return cmd
}

func newCompactCmd(rc *rootContext) *cobra.Command {
	var purgeBefore string
	var noSync bool
	cmd := &cobra.Command{
		Use:   "compact",
		Short: "Compact manifest events into a new immutable snapshot",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				ctx := cmd.Context()
				if !noSync {
					if _, err := app.SyncGuarded(ctx, false); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				}
				var floor manifest.HLC
				if purgeBefore != "" {
					t, err := time.Parse(time.RFC3339, purgeBefore)
					if err != nil {
						return usageErr("invalid --purge-before RFC3339 timestamp: %v", err)
					}
					if !rc.gf.dryRun {
						if err := confirmAction(rc.streams, rc.gf.yes, fmt.Sprintf("Permanently purge tombstones older than %s?", purgeBefore)); err != nil {
							return err
						}
					}
					floor = manifest.HLC{WallMS: t.UnixMilli()}
				}
				if rc.gf.dryRun {
					entries, err := app.Index.Entries().ListAll(true)
					if err != nil {
						return err
					}
					if rc.gf.jsonOut {
						return writeJSON(rc.streams.Out, map[string]any{
							"dry_run":     true,
							"entry_count": len(entries),
							"purge_floor": purgeBefore,
						})
					}
					fmt.Fprintf(rc.streams.Out, "Dry-run compact: %d entries\n", len(entries))
					return nil
				}
				snapName, hdr, err := app.Manifest.Compact(ctx, floor)
				if err != nil {
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, map[string]any{
						"snapshot":    snapName,
						"snap_seq":    hdr.SnapSeq,
						"entry_count": hdr.EntryCount,
						"blob_count":  hdr.BlobCount,
					})
				}
				fmt.Fprintf(rc.streams.Out, "Compacted snapshot %s (seq=%d, entries=%d, blobs=%d)\n",
					snapName, hdr.SnapSeq, hdr.EntryCount, hdr.BlobCount)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&purgeBefore, "purge-before", "", "Purge tombstones older than RFC3339 timestamp")
	cmd.Flags().BoolVar(&noSync, "no-sync", false, "Skip sync before compacting")
	return cmd
}

func newRebuildIndexCmd(rc *rootContext) *cobra.Command {
	return &cobra.Command{
		Use:   "rebuild-index",
		Short: "Rebuild local SQLite index from remote snapshots and events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				pending, err := app.Index.Outbox().HasPending()
				if err != nil {
					return err
				}
				if pending {
					return conflictErr("refusing rebuild-index while local outbox_events is non-empty")
				}
				if err := confirmAction(rc.streams, rc.gf.yes, "Rebuild local index from remote meta-* releases?"); err != nil {
					return err
				}
				sr, err := app.Manifest.SyncPull(cmd.Context())
				if err != nil {
					return err
				}
				_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, sr)
				}
				fmt.Fprintf(rc.streams.Out, "Index refreshed: snapshots=%d applied=%d quarantined=%d\n",
					sr.SnapshotsMerged, sr.EventsApplied, sr.Quarantined)
				return nil
			})
		},
	}
}
