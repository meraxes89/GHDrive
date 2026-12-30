package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/engine"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/spf13/cobra"
)

func newCheckCmd(rc *rootContext) *cobra.Command {
	var (
		doSync         bool
		oneWay         bool
		fastMode       bool
		sizeOnly       bool
		noIgnore       bool
		checkers       int
		mtimeTolerance time.Duration
		rules          []engine.FilterRule
		fFlags         extendedFilterFlags
		matchFile      string
		differFile     string
		missingSrcFile string
		missingDstFile string
		combinedFile   string
	)

	cmd := &cobra.Command{
		Use:   "check <local-path> [remote-prefix]",
		Short: "Verify local files match the GHDrive manifest (offline by default)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fastMode && sizeOnly {
				return usageErr("cannot combine --fast and --size-only")
			}
			// Reject stdout report "-" when --json is set.
			for _, p := range []string{matchFile, differFile, missingSrcFile, missingDstFile, combinedFile} {
				if p == "-" && rc.gf.jsonOut {
					return usageErr("cannot write report to '-' (stdout) when --json is enabled")
				}
			}

			fc, err := fFlags.build(rules, time.Now())
			if err != nil {
				return usageErr("%v", err)
			}

			localRoot := args[0]
			var remotePrefix string
			if len(args) == 2 {
				remotePrefix = normalizeCLIRemoteRoot(args[1])
			}

			mode := engine.CheckModeHash
			if fastMode {
				mode = engine.CheckModeFast
			} else if sizeOnly {
				mode = engine.CheckModeSize
			}

			needRemote := doSync
			needKey := doSync

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: needRemote,
				NeedKey:    needKey,
				ReadOnlyDB: !doSync,
			}, func(app *App) error {
				stdoutReport := matchFile == "-" || differFile == "-" || missingSrcFile == "-" || missingDstFile == "-" || combinedFile == "-"
				ph := rc.startSilentJSONSafeProgress(stdoutReport)
				if doSync {
					if _, err := app.Manifest.SyncPullWithOptions(cmd.Context(), manifest.SyncOptions{
						OnProgress: ph.OnSyncProgress,
					}); err != nil {
						ph.Close()
						return err
					}
				}

				var hashKey [32]byte
				if mode == engine.CheckModeHash {
					if app.Keyring != nil {
						ek, err := app.Keyring.Current()
						if err != nil {
							ph.Close()
							return err
						}
						hashKey = ek.HashKey
					} else {
						// Offline mode: derive HashKey from cached vault_header_json + GHDRIVE_KEY.
						rawVH, ok, gerr := app.Index.GetState(manifest.VaultHeaderStateKey)
						if gerr != nil {
							ph.Close()
							return gerr
						}
						if !ok || rawVH == "" {
							ph.Close()
							return usageErr("offline vault header not cached yet; run once with --sync or use --fast / --size-only")
						}
						var vh manifest.VaultHeader
						if err := json.Unmarshal([]byte(rawVH), &vh); err != nil {
							ph.Close()
							return usageErr("invalid cached vault header: %v (re-run with --sync)", err)
						}
						// Close progress temporarily if prompting for passphrase on TTY.
						ph.Close()
						pw, err := rc.acquirePassphrase(app.Config, false)
						if err != nil {
							return err
						}
						defer zeroBytes(pw)
						kr, err := manifest.DeriveKeyringFromHeader(vh, pw)
						if err != nil {
							return err
						}
						defer kr.Close()
						ek, err := kr.Current()
						if err != nil {
							return err
						}
						hashKey = ek.HashKey
						ph = rc.startSilentJSONSafeProgress(stdoutReport)
					}
				}

				if mode == engine.CheckModeHash && rc.streams.IsTTYErr && !rc.gf.quiet && !rc.gf.jsonOut && !stdoutReport {
					ph.renderer.Notify("Verifying via keyed BLAKE3 — use --fast for quick size+mtime check")
				}

				rep, err := engine.CheckDiff(cmd.Context(), app.Index, engine.CheckDiffOptions{
					LocalRoot:      localRoot,
					RemotePrefix:   remotePrefix,
					Mode:           mode,
					OneWay:         oneWay,
					NoIgnore:       noIgnore,
					Checkers:       checkers,
					MtimeTolerance: mtimeTolerance,
					HashKey:        hashKey,
					FilterConfig:   fc,
					PauseWait:      ph.pause.Wait,
					OnProgress:     ph.OnProgress,
					Logger:         rc.logger,
				})
				ph.Close()
				if err != nil {
					return err
				}

				if err := writeCheckReportFile(rc, matchFile, rep.Match); err != nil {
					return err
				}
				if err := writeCheckReportFile(rc, differFile, rep.Differ); err != nil {
					return err
				}
				if err := writeCheckReportFile(rc, missingSrcFile, rep.MissingOnSrc); err != nil {
					return err
				}
				if err := writeCheckReportFile(rc, missingDstFile, rep.MissingOnDst); err != nil {
					return err
				}
				if combinedFile != "" {
					var lines []string
					for _, p := range rep.Match {
						lines = append(lines, "= "+p)
					}
					for _, p := range rep.Differ {
						lines = append(lines, "* "+p)
					}
					for _, p := range rep.MissingOnDst {
						lines = append(lines, "+ "+p)
					}
					for _, p := range rep.MissingOnSrc {
						lines = append(lines, "- "+p)
					}
					if err := writeCheckReportFile(rc, combinedFile, lines); err != nil {
						return err
					}
				}

				if rc.gf.jsonOut {
					_ = writeJSON(rc.streams.Out, rep)
				} else {
					fmt.Fprintf(rc.streams.Out, "Check: match=%d differ=%d missing_local=%d missing_remote=%d errors=%d\n",
						len(rep.Match), len(rep.Differ), len(rep.MissingOnSrc), len(rep.MissingOnDst), len(rep.Errors))
					for _, te := range rep.Errors {
						fmt.Fprintf(rc.streams.Err, "error: %s\n", te.Error())
					}
				}

				if rep.HasDiffs() {
					return integrityErr("check found %d differing, %d local-only, %d remote-only file(s)",
						len(rep.Differ), len(rep.MissingOnDst), len(rep.MissingOnSrc))
				}
				if len(rep.Errors) > 0 {
					return fmt.Errorf("check completed with %d error(s)", len(rep.Errors))
				}
				return nil
			})
		},
	}

	f := cmd.Flags()
	f.BoolVar(&doSync, "sync", false, "Sync manifest from remote before checking")
	f.BoolVar(&oneWay, "one-way", false, "Only check local files exist on remote (ignore remote-only)")
	f.BoolVar(&fastMode, "fast", false, "Compare size and mtime tolerance only (no credentials needed)")
	f.BoolVar(&sizeOnly, "size-only", false, "Compare file sizes only (no credentials needed)")
	f.BoolVar(&noIgnore, "no-ignore", false, "Disable .ghdriveignore")
	f.IntVar(&checkers, "checkers", engine.DefaultCheckWorkers, "Concurrent file checker workers (1..32)")
	f.DurationVar(&mtimeTolerance, "mtime-tolerance", 0, "Allowed mtime difference for --fast mode")
	f.StringVar(&matchFile, "match", "", "Write matching paths to file (or '-' for stdout)")
	f.StringVar(&differFile, "differ", "", "Write differing paths to file (or '-' for stdout)")
	f.StringVar(&missingSrcFile, "missing-on-src", "", "Write remote-only paths to file (or '-' for stdout)")
	f.StringVar(&missingDstFile, "missing-on-dst", "", "Write local-only paths to file (or '-' for stdout)")
	f.StringVar(&combinedFile, "combined", "", "Write combined '=/*/+/-' report to file (or '-' for stdout)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "include"}, "include", "Include glob pattern (ordered)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "exclude"}, "exclude", "Exclude glob pattern (ordered)")
	f.Var(&orderedFilterValue{rules: &rules, mode: "filter"}, "filter", "Ordered filter rule ('+ <glob>' or '- <glob>')")
	fFlags.register(f)
	return cmd
}

func writeCheckReportFile(rc *rootContext, target string, lines []string) error {
	if target == "" {
		return nil
	}
	var buf strings.Builder
	for _, l := range lines {
		buf.WriteString(l)
		buf.WriteByte('\n')
	}
	if target == "-" {
		_, err := rc.streams.Out.Write([]byte(buf.String()))
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ghdrive-check-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(buf.String()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, target)
}
