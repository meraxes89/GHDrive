package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type extendedFilterFlags struct {
	minSize          string
	maxSize          string
	minAge           string
	maxAge           string
	excludeIfPresent []string
}

func (ef *extendedFilterFlags) register(f *pflag.FlagSet) {
	f.StringVar(&ef.minSize, "min-size", "", "Skip files smaller than N bytes (e.g. 10KiB)")
	f.StringVar(&ef.maxSize, "max-size", "", "Skip files larger than N bytes (0 matches empty files only)")
	f.StringVar(&ef.minAge, "min-age", "", "Skip files newer than duration/timestamp (e.g. 7d, 3M, 2026-01-01)")
	f.StringVar(&ef.maxAge, "max-age", "", "Skip files older than duration/timestamp (e.g. 24h, 2w, 1y)")
	f.StringArrayVar(&ef.excludeIfPresent, "exclude-if-present", nil, "Skip directory if bare marker file exists (e.g. .nobackup)")
}

func (ef *extendedFilterFlags) build(rules []engine.FilterRule, now time.Time) (*engine.FilterConfig, error) {
	if ef.minSize == "" && ef.maxSize == "" && ef.minAge == "" && ef.maxAge == "" && len(ef.excludeIfPresent) == 0 {
		return nil, nil
	}
	fc := engine.DefaultFilterConfig()
	fc.Rules = rules
	fc.Now = now
	if ef.minSize != "" {
		n, err := config.ParseSize(ef.minSize)
		if err != nil {
			return nil, fmt.Errorf("invalid --min-size %q: %w", ef.minSize, err)
		}
		fc.MinSize = n
	}
	if ef.maxSize != "" {
		n, err := config.ParseSize(ef.maxSize)
		if err != nil {
			return nil, fmt.Errorf("invalid --max-size %q: %w", ef.maxSize, err)
		}
		fc.MaxSize = n
	}
	if ef.minAge != "" {
		d, err := engine.ParseAge(ef.minAge, now)
		if err != nil {
			return nil, fmt.Errorf("invalid --min-age %q: %w", ef.minAge, err)
		}
		fc.MinAge = d
	}
	if ef.maxAge != "" {
		d, err := engine.ParseAge(ef.maxAge, now)
		if err != nil {
			return nil, fmt.Errorf("invalid --max-age %q: %w", ef.maxAge, err)
		}
		fc.MaxAge = d
	}
	if err := engine.ValidateExcludeIfPresent(ef.excludeIfPresent); err != nil {
		return nil, err
	}
	fc.ExcludeIfPresent = ef.excludeIfPresent
	return &fc, nil
}

func newPushCmd(rc *rootContext) *cobra.Command {
	var opts engine.PushOptions
	var rules []engine.FilterRule
	var fFlags extendedFilterFlags
	var commitBytes, maxRAM, maxStaging, maxTransfer int64
	var cutoffStr, orderStr string

	cmd := &cobra.Command{
		Use:   "push <local-path> [remote-prefix]",
		Short: "Encrypt and upload local files to GHDrive",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, err := engine.ParseCutoffMode(cutoffStr)
			if err != nil {
				return usageErr("%v", err)
			}
			order, err := engine.ParseOrderBy(orderStr)
			if err != nil {
				return usageErr("%v", err)
			}
			fc, err := fFlags.build(rules, time.Now())
			if err != nil {
				return usageErr("%v", err)
			}
			opts.OrderBy = order
			opts.LocalRoot = args[0]
			if len(args) == 2 {
				opts.RemotePrefix = normalizeCLIRemoteRoot(args[1])
			}
			if err := engine.ValidateBackupConfig(opts.Backup, opts.RemotePrefix); err != nil {
				return usageErr("%v", err)
			}
			opts.DryRun = rc.gf.dryRun
			opts.Filters = rules
			opts.FilterConfig = fc
			opts.CommitEveryBytes = commitBytes
			opts.MaxRAMBuffer = maxRAM
			opts.MaxStagingDiskBytes = maxStaging
			opts.ShutdownCtx = rc.shutdownCtx

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				if err := app.Alloc.Init(cmd.Context()); err != nil {
					return err
				}
				ph := rc.startTransferProgress()
				opts.OnProgress = ph.OnProgress
				opts.PauseWait = ph.pause.Wait

				runCtx := cmd.Context()
				if maxTransfer > 0 {
					var cancel context.CancelFunc
					runCtx, cancel = context.WithCancel(cmd.Context())
					defer cancel()
					opts.Budget = engine.NewTransferBudget(maxTransfer, mode, cancel)
				}

				res, err := app.Engine.Push(runCtx, opts)
				ph.Close()
				if err == nil && !opts.DryRun {
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				}
				if rc.gf.jsonOut {
					_ = writeNDJSON(rc.streams.Out, map[string]any{
						"type":   "result",
						"result": res,
					})
				} else {
					prefix := ""
					if res.DryRun {
						prefix = "[dry-run] "
					}
					fmt.Fprintf(rc.streams.Out, "%sPush: scanned=%d planned=%d skipped=%d done=%d deleted=%d failed=%d blobs_up=%d dedup=%d logical=%s wire=%s\n",
						prefix, res.FilesScanned, res.FilesPlanned, res.FilesSkipped, res.FilesDone,
						res.FilesDeleted, res.FilesFailed, res.BlobsUploaded, res.BlobsDeduped,
						formatBytes(res.BytesLogical), formatBytes(res.BytesWire))
					for _, w := range res.Warnings {
						fmt.Fprintf(rc.streams.Err, "warning: %s\n", w)
					}
					for _, te := range res.Errors {
						fmt.Fprintf(rc.streams.Err, "error: %s\n", te.Error())
					}
				}
				if err != nil {
					return err
				}
				if len(res.Errors) > 0 {
					return fmt.Errorf("push completed with %d error(s)", len(res.Errors))
				}
				return nil
			})
		},
	}

	f := cmd.Flags()
	f.BoolVar(&opts.DeleteRemote, "delete", false, "Delete remote files absent locally (deferred barrier)")
	f.BoolVar(&opts.DeleteExcluded, "delete-excluded", false, "Allow --delete to remove ignored/excluded remote files")
	f.IntVar(&opts.MaxDelete, "max-delete", engine.DefaultMaxDelete, "Maximum remote deletions (-1 unlimited)")
	f.BoolVar(&opts.AllowEmptyRootDelete, "allow-empty-root-delete", false, "Allow --delete when LocalRoot has 0 files")
	f.BoolVar(&opts.AllowDeleteOnScanError, "allow-delete-on-scan-error", false, "Allow --delete despite scan errors")
	f.BoolVar(&opts.NoIgnore, "no-ignore", false, "Disable .ghdriveignore")
	f.BoolVar(&opts.CreateEmptyDirs, "create-empty-dirs", false, "Record explicit entries for empty directories")
	f.BoolVar(&opts.ChecksumDiff, "checksum", false, "Compare keyed BLAKE3 hash instead of size/mtime")
	f.BoolVar(&opts.SizeOnly, "size-only", false, "Skip files with matching size regardless of mtime")
	f.BoolVar(&opts.NoHashFallback, "no-hash-fallback", false, "Do not fall back to hashing when size matches and mtime differs")
	f.DurationVar(&opts.MtimeTolerance, "mtime-tolerance", 0, "Allowed mtime difference for fast-path diff")
	f.IntVar(&opts.Checkers, "checkers", engine.DefaultCheckWorkers, "Concurrent file checker workers (1..32)")
	f.BoolVar(&opts.VerifyDedup, "verify-dedup", false, "Confirm deduplicated blobs via store.Head")
	f.BoolVar(&opts.RecoverOutbox, "recover-outbox", false, "Replace un-uploaded retired outbox seq with OpNoop")
	f.IntVar(&opts.UploadWorkers, "workers", engine.DefaultUploadWorkers, "Concurrent upload workers")
	f.IntVar(&opts.CommitEveryBlob, "commit-every-blobs", engine.DefaultCommitEveryBlob, "Commit checkpoint every N blobs")
	f.IntVar(&opts.CommitEveryOps, "commit-every-ops", engine.DefaultCommitEveryOps, "Commit checkpoint every N ops")
	f.Var(&byteSizeValue{target: &commitBytes}, "commit-every-bytes", "Commit checkpoint every N metadata bytes")
	f.DurationVar(&opts.CommitEveryTime, "commit-every-time", engine.DefaultCommitEveryTime, "Commit checkpoint interval")
	f.Var(&byteSizeValue{target: &maxRAM}, "max-ram-buffer", "RAM limit per encrypted staging buffer")
	f.Var(&byteSizeValue{target: &maxStaging}, "max-staging-disk", "Maximum total staging disk bytes")
	f.Var(&byteSizeValue{target: &maxTransfer}, "max-transfer", "Stop cleanly after transferring N bytes (e.g. 2GiB)")
	f.StringVar(&cutoffStr, "cutoff-mode", "soft", "Quota cutoff mode: soft, hard, or cautious")
	f.StringVar(&orderStr, "order-by", "name,asc", "Transfer order: name|size|modtime[,asc|desc]")
	f.StringVar(&opts.Backup.Dir, "backup-dir", "", "Move overwritten/deleted remote files into this prefix (zero-copy)")
	f.StringVar(&opts.Backup.Suffix, "suffix", "", "Suffix appended to backed-up files (requires --backup-dir)")
	f.BoolVar(&opts.Backup.KeepExtension, "suffix-keep-extension", false, "Insert --suffix before file extension (requires --backup-dir)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "include"}, "include", "Include glob pattern (ordered)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "exclude"}, "exclude", "Exclude glob pattern (ordered)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "filter"}, "filter", "Ordered filter rule ('+ <glob>' or '- <glob>')")
	fFlags.register(f)
	return cmd
}

func newPullCmd(rc *rootContext) *cobra.Command {
	var opts engine.PullOptions
	var rules []engine.FilterRule
	var fFlags extendedFilterFlags
	var noOverwrite bool
	var noSync bool
	var mergeGap, maxTransfer int64
	var cutoffStr, orderStr string

	cmd := &cobra.Command{
		Use:   "pull <remote-prefix> <local-dir>",
		Short: "Download, verify, and decrypt files from GHDrive (use \"\" or . for root)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, err := engine.ParseCutoffMode(cutoffStr)
			if err != nil {
				return usageErr("%v", err)
			}
			order, err := engine.ParseOrderBy(orderStr)
			if err != nil {
				return usageErr("%v", err)
			}
			fc, err := fFlags.build(rules, time.Now())
			if err != nil {
				return usageErr("%v", err)
			}
			opts.OrderBy = order
			opts.RemotePrefix = normalizeCLIRemoteRoot(args[0])
			opts.LocalRoot = args[1]
			opts.DryRun = rc.gf.dryRun
			opts.SyncFirst = engine.BoolPtr(!noSync)
			opts.Overwrite = engine.BoolPtr(!noOverwrite)
			opts.Filters = rules
			opts.FilterConfig = fc
			opts.RangeMergeGap = mergeGap
			opts.MtimeToleranceSet = cmd.Flags().Changed("mtime-tolerance")

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				ph := rc.startTransferProgress()
				opts.OnProgress = ph.OnProgress
				opts.PauseWait = ph.pause.Wait

				runCtx := cmd.Context()
				if maxTransfer > 0 {
					var cancel context.CancelFunc
					runCtx, cancel = context.WithCancel(cmd.Context())
					defer cancel()
					opts.Budget = engine.NewTransferBudget(maxTransfer, mode, cancel)
				}

				res, err := app.Engine.Pull(runCtx, opts)
				ph.Close()
				if err == nil && !noSync {
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				}
				if rc.gf.jsonOut {
					_ = writeNDJSON(rc.streams.Out, map[string]any{
						"type":   "result",
						"result": res,
					})
				} else {
					prefix := ""
					if res.DryRun {
						prefix = "[dry-run] "
					}
					fmt.Fprintf(rc.streams.Out, "%sPull: scanned=%d planned=%d skipped=%d done=%d failed=%d blobs=%d ranges=%d logical=%s wire=%s\n",
						prefix, res.FilesScanned, res.FilesPlanned, res.FilesSkipped, res.FilesDone,
						res.FilesFailed, res.BlobsDownloaded, res.RangeRequests,
						formatBytes(res.BytesLogical), formatBytes(res.BytesWire))
					for _, w := range res.Warnings {
						fmt.Fprintf(rc.streams.Err, "warning: %s\n", w)
					}
					for _, te := range res.Errors {
						fmt.Fprintf(rc.streams.Err, "error: %s\n", te.Error())
					}
				}
				if err != nil {
					return err
				}
				if len(res.Errors) > 0 {
					return fmt.Errorf("pull completed with %d error(s)", len(res.Errors))
				}
				return nil
			})
		},
	}

	f := cmd.Flags()
	f.BoolVar(&noSync, "no-sync", false, "Skip remote sync before pulling")
	f.BoolVar(&opts.ChecksumVerify, "checksum", false, "Verify existing local files by keyed BLAKE3")
	f.BoolVar(&opts.SizeOnly, "size-only", false, "Skip files with matching size regardless of mtime")
	f.BoolVar(&opts.NoHashFallback, "no-hash-fallback", false, "Do not fall back to hashing when size matches and mtime differs")
	f.BoolVar(&opts.NoUpdateModtime, "no-update-modtime", false, "Do not heal local mtime after a verified hash match")
	f.DurationVar(&opts.MtimeTolerance, "mtime-tolerance", 0, "Allowed mtime difference for fast-path skip (auto-probed when unset)")
	f.IntVar(&opts.Checkers, "checkers", engine.DefaultCheckWorkers, "Concurrent file checker workers (1..32)")
	f.BoolVar(&noOverwrite, "no-overwrite", false, "Skip differing existing local files")
	f.IntVar(&opts.DownloadWorkers, "workers", engine.DefaultDownloadWorkers, "Concurrent download workers")
	f.Float64Var(&opts.CoalesceRatio, "coalesce-ratio", engine.DefaultCoalesceRatio, "Frame-aligned wire ratio threshold for full-blob fetch")
	f.IntVar(&opts.CoalesceMinEntries, "coalesce-min", engine.DefaultCoalesceMinEntry, "Entry count threshold for full-blob fetch")
	f.IntVar(&opts.MaxRangeRequests, "max-range-requests", engine.DefaultMaxRangeRequests, "Max merged HTTP Range requests per blob")
	f.Var(&byteSizeValue{target: &mergeGap}, "range-merge-gap", "Max gap to merge adjacent frame ranges")
	f.IntVar(&opts.MaxOpenWriters, "max-open-writers", engine.DefaultMaxOpenWriters, "Max concurrent open temp writers per pack")
	f.Var(&byteSizeValue{target: &maxTransfer}, "max-transfer", "Stop cleanly after transferring N bytes (e.g. 2GiB)")
	f.StringVar(&cutoffStr, "cutoff-mode", "soft", "Quota cutoff mode: soft, hard, or cautious")
	f.StringVar(&orderStr, "order-by", "name,asc", "Transfer order: name|size|modtime[,asc|desc]")
	f.Var(&orderedFilterValue{rules: &rules, mode: "include"}, "include", "Include glob pattern (ordered)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "exclude"}, "exclude", "Exclude glob pattern (ordered)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "filter"}, "filter", "Ordered filter rule ('+ <glob>' or '- <glob>')")
	fFlags.register(f)
	return cmd
}

func normalizeCLIRemoteRoot(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\\", "/"))
	if s == "" || s == "/" || s == "." {
		return ""
	}
	return strings.Trim(s, "/")
}
