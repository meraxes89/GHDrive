package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/volume"
	"github.com/spf13/cobra"
)

func newFsckCmd(rc *rootContext) *cobra.Command {
	var localOnly, deep, strict bool
	cmd := &cobra.Command{
		Use:   "fsck",
		Short: "Audit vault integrity (fast structural check by default; --deep verifies ciphertext)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: !localOnly,
				NeedKey:    !localOnly,
				ReadOnlyDB: localOnly,
			}, func(app *App) error {
				if localOnly {
					conflicts, err := app.Index.Entries().ValidateTreeConflicts()
					if err != nil {
						return err
					}
					quarantined, err := app.Index.Quarantine().List()
					if err != nil {
						return err
					}
					rep := map[string]any{
						"local_only":  true,
						"conflicts":   len(conflicts),
						"quarantined": len(quarantined),
					}
					if rc.gf.jsonOut {
						_ = writeJSON(rc.streams.Out, rep)
					} else {
						fmt.Fprintf(rc.streams.Out, "Local fsck: conflicts=%d quarantined=%d\n", len(conflicts), len(quarantined))
					}
					if len(conflicts) > 0 || (strict && len(quarantined) > 0) {
						return integrityErr("local fsck detected %d conflict(s)", len(conflicts))
					}
					return nil
				}

				rep, err := volume.RunAudit(cmd.Context(), app.Manifest, volume.AuditOptions{
					Deep: deep,
				})
				if err != nil {
					return err
				}
				if rc.gf.jsonOut {
					_ = writeJSON(rc.streams.Out, rep)
				} else {
					fmt.Fprintf(rc.streams.Out, "fsck: findings=%d critical=%v\n", len(rep.Findings), rep.HasCritical())
					for _, f := range rep.Findings {
						fmt.Fprintf(rc.streams.Err, "[%s] %s: %s\n", f.Severity, f.Code, f.Detail)
					}
				}
				if rep.HasCritical() || (strict && len(rep.Findings) > 0) {
					return integrityErr("fsck found %d issue(s)", len(rep.Findings))
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "Check local SQLite index only (no credentials needed)")
	cmd.Flags().BoolVar(&deep, "deep", false, "Download and verify AEAD decryption, keyed BLAKE3, and GHPK footers")
	cmd.Flags().BoolVar(&strict, "strict", false, "Exit 4 on warnings as well as critical findings")
	return cmd
}

func newRepairCmd(rc *rootContext) *cobra.Command {
	var execute bool
	cmd := &cobra.Command{
		Use:   "repair",
		Short: "Reconcile missing blob location rows (dry-run unless --execute)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if rc.gf.dryRun && execute {
				return usageErr("cannot combine --dry-run and --execute")
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				if _, err := app.SyncGuarded(cmd.Context(), false); err != nil {
					return err
				}
				if !execute {
					fmt.Fprintln(rc.streams.Out, "Dry-run repair: pass --execute to apply missing-location repairs")
					return nil
				}
				if err := confirmAction(rc.streams, rc.gf.yes, "Run RepairMissingLocations against remote volumes?"); err != nil {
					return err
				}
				res, err := volume.RepairMissingLocations(cmd.Context(), app.Manifest)
				if err != nil {
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, res)
				}
				fmt.Fprintf(rc.streams.Out, "Repair: scanned=%d repaired=%d\n",
					res.Scanned, res.Repaired)
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&execute, "execute", false, "Actually write repaired locations")
	return cmd
}

func newGCCmd(rc *rootContext) *cobra.Command {
	var (
		execute          bool
		ignoreQuarantine bool
		pruneDuplicates  bool
		unsafeZeroGrace  bool
		grace            time.Duration
		blobGrace        time.Duration
		orphanGrace      time.Duration
		metaEventGrace   time.Duration
		metaSnapGrace    time.Duration
		minKeepSnaps     int
		maxDeletes       int
	)
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Two-phase garbage collector (dry-run by default; requires --execute to mutate)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if rc.gf.dryRun && execute {
				return usageErr("cannot combine --dry-run and --execute")
			}
			if execute && !rc.gf.yes && !rc.streams.IsTTYIn {
				return usageErr("gc --execute requires --yes on non-TTY stdin")
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				if _, err := app.SyncGuarded(cmd.Context(), false); err != nil {
					return err
				}
				if execute {
					if err := confirmAction(rc.streams, rc.gf.yes, "Execute garbage collection plan?"); err != nil {
						return err
					}
				}
				if grace > 0 {
					if blobGrace == 0 {
						blobGrace = grace
					}
					if orphanGrace == 0 {
						orphanGrace = grace
					}
					if metaEventGrace == 0 {
						metaEventGrace = grace
					}
					if metaSnapGrace == 0 {
						metaSnapGrace = grace
					}
				}
				plan, err := volume.RunGC(cmd.Context(), app.Manifest, volume.GCOptions{
					Execute:          execute,
					SkipSync:         true,
					IgnoreQuarantine: ignoreQuarantine,
					PruneDuplicates:  pruneDuplicates,
					UnsafeZeroGrace:  unsafeZeroGrace,
					BlobRetireGrace:  blobGrace,
					OrphanGrace:      orphanGrace,
					MetaEventGrace:   metaEventGrace,
					MetaSnapGrace:    metaSnapGrace,
					MinKeepSnapshots: minKeepSnaps,
					MaxDeletes:       maxDeletes,
				})
				if err != nil {
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, plan)
				}
				mode := "dry-run"
				if execute {
					mode = "executed"
				}
				fmt.Fprintf(rc.streams.Out, "GC (%s): actions=%d retired=%d deleted=%d canceled=%d\n",
					mode, len(plan.Actions), plan.Retired, plan.Deleted, plan.Canceled)
				return nil
			})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&execute, "execute", false, "Actually execute GC actions (dry-run when omitted)")
	f.BoolVar(&ignoreQuarantine, "ignore-quarantine", false, "Allow GC despite quarantined events")
	f.BoolVar(&pruneDuplicates, "prune-duplicates", false, "Allow pruning duplicate blob replicas")
	f.BoolVar(&unsafeZeroGrace, "unsafe-zero-grace", false, "Allow zero grace durations")
	f.DurationVar(&grace, "grace", 0, "Shorthand grace duration for all scopes")
	f.DurationVar(&blobGrace, "blob-grace", 0, "Blob retire-to-sweep grace duration")
	f.DurationVar(&orphanGrace, "orphan-grace", 0, "Orphan blob grace duration")
	f.DurationVar(&metaEventGrace, "event-grace", 0, "Meta event grace duration")
	f.DurationVar(&metaSnapGrace, "snap-grace", 0, "Meta snapshot grace duration")
	f.IntVar(&minKeepSnaps, "min-keep-snapshots", 0, "Minimum snapshots to keep")
	f.IntVar(&maxDeletes, "max-deletes", 0, "Maximum deletions per run")
	return cmd
}

func newInspectEventCmd(rc *rootContext) *cobra.Command {
	return &cobra.Command{
		Use:   "inspect-event <release-tag> <asset-name>",
		Short: "Download, decrypt, and print a GHM1 event or snapshot as JSON",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			tag, asset := args[0], args[1]
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				r, _, err := app.Store.Get(cmd.Context(), tag, asset)
				if err != nil {
					return err
				}
				defer r.Close()
				enc, err := io.ReadAll(io.LimitReader(r, manifest.MaxEventPlainBytes+1024*1024))
				if err != nil {
					return err
				}
				plain, err := manifest.DecryptMetaBlob(app.Keyring, "meta", asset, enc, manifest.MaxEventPlainBytes)
				if err != nil {
					return err
				}
				ev, err := manifest.DecodeEvent(plain)
				if err != nil {
					return err
				}
				return writeJSON(rc.streams.Out, ev)
			})
		},
	}
}

func newQuarantineCmd(rc *rootContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quarantine",
		Short: "Inspect quarantined manifest events",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List locally quarantined events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{ReadOnlyDB: true}, func(app *App) error {
				list, err := app.Index.Quarantine().List()
				if err != nil {
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, list)
				}
				if len(list) == 0 {
					fmt.Fprintln(rc.streams.Out, "No quarantined events.")
					return nil
				}
				for _, q := range list {
					fmt.Fprintf(rc.streams.Out, "%s/%s  reason=%s  detail=%s\n", q.ReleaseTag, q.AssetName, q.Reason, q.Detail)
				}
				return nil
			})
		},
	})
	return cmd
}
