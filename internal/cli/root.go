package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"time"

	"github.com/meraxes89/GHDrive/internal/bwlimit"
	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/logx"
	"github.com/meraxes89/GHDrive/internal/progress"
	"github.com/spf13/cobra"
)

// globalFlags holds root-level CLI options shared by all subcommands.
type globalFlags struct {
	envFile           string
	repo              string
	apiURL            string
	uploadURL         string
	stateDir          string
	cacheDir          string
	localStore        string
	keyStdin          bool
	jsonOut           bool
	quiet             bool
	verbose           int
	logLevel          string
	logFormat         string
	logFile           string
	logFileFormat     string
	logFileMaxSize    int64
	logFileMaxBackups int
	noProgress        bool
	progress          bool
	progressInterval  time.Duration
	statsInterval     time.Duration
	statsOneLine      bool
	noInteractive     bool
	bwLimitSpec       string
	bwLimiter         *bwlimit.DualLimiter
	tpsLimit          float64
	tpsLimitBurst     int
	dryRun            bool
	yes               bool
}

type rootContext struct {
	streams     IOStreams
	gf          *globalFlags
	primaryCtx  context.Context
	shutdownCtx context.Context
	sigCtrl     *signalController
	logCore     *logx.Core
	logger      *slog.Logger
}

// initLogging validates logging flags/env vars and builds the shared *logx.Core.
func (rc *rootContext) initLogging(cmd *cobra.Command) error {
	gf := rc.gf
	pf := cmd.Root().PersistentFlags()
	explicitLogLevel := pf.Changed("log-level")
	explicitLogFormat := pf.Changed("log-format")
	explicitVerbose := gf.verbose > 0
	explicitQuiet := gf.quiet

	// Reject contradictory CLI flags on the same invocation (Exit Code 2).
	if explicitQuiet && explicitVerbose {
		return usageErr("cannot combine --quiet/-q with --verbose/-v")
	}
	if explicitLogLevel && (explicitQuiet || explicitVerbose) {
		return usageErr("cannot combine --log-level with --quiet/-q or --verbose/-v")
	}
	if gf.progress && gf.noProgress {
		return usageErr("cannot combine --progress/-P with --no-progress")
	}
	if gf.progressInterval < progress.MinInterval || gf.progressInterval > progress.MaxInterval {
		return usageErr("--progress-interval must be between %s and %s (got %s)", progress.MinInterval, progress.MaxInterval, gf.progressInterval)
	}
	if gf.statsInterval < 0 {
		return usageErr("--stats must be >= 0 (got %s)", gf.statsInterval)
	}
	bwSpec := gf.bwLimitSpec
	if bwSpec == "" {
		bwSpec = os.Getenv("GHDRIVE_BWLIMIT")
	}
	if bwSpec != "" {
		up, down, err := bwlimit.ParseSpec(bwSpec, config.ParseSize)
		if err != nil {
			return usageErr("invalid --bwlimit %q: %v", bwSpec, err)
		}
		dl, err := bwlimit.NewDualLimiter(up, down, nil)
		if err != nil {
			return usageErr("%v", err)
		}
		gf.bwLimiter = dl
	}
	if gf.tpsLimit < 0 {
		return usageErr("--tpslimit must be >= 0 (got %v)", gf.tpsLimit)
	}
	if gf.tpsLimitBurst < 1 || gf.tpsLimitBurst > 100 {
		return usageErr("--tpslimit-burst must be in [1, 100] (got %d)", gf.tpsLimitBurst)
	}

	// Resolve primary level (CLI > GHDRIVE_LOG_LEVEL > NOTICE default).
	primaryLevel := logx.LevelNotice
	if envLvl := os.Getenv("GHDRIVE_LOG_LEVEL"); envLvl != "" {
		lvl, err := logx.ParseLevel(envLvl)
		if err != nil {
			return usageErr("invalid GHDRIVE_LOG_LEVEL: %v", err)
		}
		primaryLevel = lvl
	}
	switch {
	case explicitLogLevel:
		lvl, err := logx.ParseLevel(gf.logLevel)
		if err != nil {
			return usageErr("%v", err)
		}
		primaryLevel = lvl
	case explicitQuiet:
		primaryLevel = logx.LevelError
	case gf.verbose >= 2:
		primaryLevel = logx.LevelDebug
	case gf.verbose == 1:
		primaryLevel = logx.LevelInfo
	}

	// Resolve format (CLI > GHDRIVE_LOG_FORMAT > date,time).
	primaryFormat := logx.DefaultFormat
	if envFmt := os.Getenv("GHDRIVE_LOG_FORMAT"); envFmt != "" {
		f, err := logx.ParseFormat(envFmt)
		if err != nil {
			return usageErr("invalid GHDRIVE_LOG_FORMAT: %v", err)
		}
		primaryFormat = f
	}
	if explicitLogFormat {
		f, err := logx.ParseFormat(gf.logFormat)
		if err != nil {
			return usageErr("%v", err)
		}
		primaryFormat = f
	}

	// Preserve S8 --json stderr error purity.
	if gf.jsonOut {
		if !explicitVerbose && !explicitLogLevel {
			primaryLevel = logx.LevelOff
		} else if !explicitLogFormat {
			primaryFormat |= logx.FormatJSON
		}
	}

	primaryColor := rc.streams.IsTTYErr && (primaryFormat&logx.FormatJSON == 0)
	primary := logx.SinkConfig{
		Writer: rc.streams.Err,
		Level:  primaryLevel,
		Format: primaryFormat,
		Color:  primaryColor,
	}

	var extras []logx.SinkConfig
	logFile := gf.logFile
	if logFile == "" {
		logFile = os.Getenv("GHDRIVE_LOG_FILE")
	}
	if logFile != "" {
		fileFormat := primaryFormat &^ logx.FormatJSON
		if explicitLogFormat {
			fileFormat = primaryFormat
		}
		if gf.logFileFormat != "" {
			f, err := logx.ParseFormat(gf.logFileFormat)
			if err != nil {
				return usageErr("invalid --log-file-format: %v", err)
			}
			fileFormat = f
		}
		fileLevel := primaryLevel
		if fileLevel == logx.LevelOff && gf.jsonOut && !explicitVerbose && !explicitLogLevel {
			fileLevel = logx.LevelNotice
		}
		rf, err := logx.OpenRotatingFile(logx.FileOptions{
			Path:       logFile,
			MaxSize:    gf.logFileMaxSize,
			MaxBackups: gf.logFileMaxBackups,
			OnError: func(e error) {
				if !gf.jsonOut && !gf.quiet {
					fmt.Fprintf(rc.streams.Err, "warning: log file: %v\n", e)
				}
			},
		})
		if err != nil {
			return usageErr("%v", err)
		}
		extras = append(extras, logx.SinkConfig{
			Writer: rf,
			Level:  fileLevel,
			Format: fileFormat,
			Color:  false,
		})
	}

	rc.logCore = logx.NewCore(primary, extras...)
	rc.logger = rc.logCore.Logger()
	return nil
}

// Execute runs the GHDrive CLI and returns a deterministic exit code.
func Execute(args []string, streams IOStreams) int {
	gf := &globalFlags{
		logFileMaxSize:    logx.DefaultLogFileMaxSize,
		logFileMaxBackups: logx.DefaultLogFileMaxBackups,
		progressInterval:  progress.DefaultInterval,
		statsInterval:     progress.DefaultPlainInterval,
		tpsLimitBurst:     1,
	}
	primaryCtx, shutdownCtx, sigCtrl, cleanup := signalContexts(streams, false)
	defer cleanup()

	rc := &rootContext{
		streams:     streams,
		gf:          gf,
		primaryCtx:  primaryCtx,
		shutdownCtx: shutdownCtx,
		sigCtrl:     sigCtrl,
		logger:      logx.Discard(),
	}
	defer func() {
		if rc.logCore != nil {
			_ = rc.logCore.Close()
			rc.logCore = nil
		}
	}()

	root := newRootCommand(rc)
	root.SetArgs(args)
	root.SetIn(streams.In)
	root.SetOut(streams.Out)
	root.SetErr(streams.Err)

	err := root.ExecuteContext(primaryCtx)
	if err == nil {
		return ExitOK
	}
	if errors.Is(err, syscall.EPIPE) {
		return ExitOK
	}

	code, kind, retryable := classifyError(err)
	if gf.jsonOut {
		writeJSONError(streams.Err, err, code, kind, retryable)
	} else {
		fmt.Fprintf(streams.Err, "error: %s\n", err.Error())
	}
	return code
}

func newRootCommand(rc *rootContext) *cobra.Command {
	gf := rc.gf
	cmd := &cobra.Command{
		Use:           "ghdrive",
		Short:         "Encrypted, content-addressed object storage backed by GitHub Releases",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return rc.initLogging(cmd)
		},
	}

	pf := cmd.PersistentFlags()
	pf.StringVar(&gf.envFile, "env", "", "Path to .env.local file")
	pf.StringVar(&gf.repo, "repo", "", "Override GHDRIVE_REPO (owner/name)")
	pf.StringVar(&gf.apiURL, "api-url", "", "Override GitHub API base URL")
	pf.StringVar(&gf.uploadURL, "upload-url", "", "Override GitHub upload base URL")
	pf.StringVar(&gf.stateDir, "state-dir", "", "Override durable StateDir")
	pf.StringVar(&gf.cacheDir, "cache-dir", "", "Override ephemeral CacheDir")
	pf.StringVar(&gf.localStore, "local-store", "", "Use LocalFSStore directory instead of GitHub Releases")
	pf.BoolVar(&gf.keyStdin, "key-stdin", false, "Read encryption passphrase from stdin")
	pf.BoolVar(&gf.jsonOut, "json", false, "Emit machine-readable JSON/NDJSON on stdout")
	pf.BoolVarP(&gf.quiet, "quiet", "q", false, "Suppress progress and non-error info on stderr (ERROR only)")
	pf.CountVarP(&gf.verbose, "verbose", "v", "Increase log verbosity (-v=INFO, -vv=DEBUG)")
	pf.StringVar(&gf.logLevel, "log-level", "", "Log level: debug, info, notice, warn, error, off")
	pf.StringVar(&gf.logFormat, "log-format", "", "Comma-separated log format: date,time,microseconds,UTC,shortfile,longfile,pid,nolevel,json")
	pf.StringVar(&gf.logFile, "log-file", "", "Append structured logs to rotating file (0600)")
	pf.StringVar(&gf.logFileFormat, "log-file-format", "", "Format for --log-file (defaults to --log-format)")
	pf.Var(&byteSizeValue{target: &gf.logFileMaxSize, raw: "50MiB"}, "log-file-max-size", "Max --log-file size before rotation (0 disables)")
	pf.IntVar(&gf.logFileMaxBackups, "log-file-max-backups", logx.DefaultLogFileMaxBackups, "Number of rotated log backups to keep")
	pf.BoolVar(&gf.noProgress, "no-progress", false, "Disable progress output")
	pf.BoolVarP(&gf.progress, "progress", "P", false, "Show live progress bar")
	pf.DurationVar(&gf.progressInterval, "progress-interval", progress.DefaultInterval, "Progress refresh interval (100ms..10s)")
	pf.DurationVar(&gf.statsInterval, "stats", progress.DefaultPlainInterval, "Periodic stats log interval on non-TTY (0 = milestones only)")
	pf.BoolVar(&gf.statsOneLine, "stats-one-line", false, "Start TTY progress in compact single-line mode")
	pf.BoolVar(&gf.noInteractive, "no-interactive", false, "Disable TTY interactive hotkeys")
	pf.StringVar(&gf.bwLimitSpec, "bwlimit", "", "Bandwidth limit (<rate> or <up>:<down>, e.g. 5MiB or 10MiB:2MiB)")
	pf.Float64Var(&gf.tpsLimit, "tpslimit", 0, "Max GitHub API transactions/sec (0 = unlimited)")
	pf.IntVar(&gf.tpsLimitBurst, "tpslimit-burst", 1, "Burst tokens for --tpslimit (1..100)")
	pf.BoolVarP(&gf.dryRun, "dry-run", "n", false, "Preview side effects without mutating state")
	pf.BoolVarP(&gf.yes, "yes", "y", false, "Skip interactive confirmation prompts (does not imply --execute)")

	cmd.AddCommand(
		newVersionCmd(rc),
		newSetupCmd(rc),
		newInitCmd(rc),
		newDoctorCmd(rc),
		newSyncCmd(rc),
		newCompactCmd(rc),
		newRebuildIndexCmd(rc),
		newPushCmd(rc),
		newPullCmd(rc),
		newCheckCmd(rc),
		newSelfUpdateCmd(rc),
		newServeCmd(rc),
		newGUICmd(rc),
		newLsCmd(rc),
		newDuCmd(rc),
		newTreeCmd(rc),
		newFindCmd(rc),
		newStatCmd(rc),
		newCatCmd(rc),
		newStatusCmd(rc),
		newRmCmd(rc),
		newMvCmd(rc),
		newFsckCmd(rc),
		newRepairCmd(rc),
		newGCCmd(rc),
		newInspectEventCmd(rc),
		newQuarantineCmd(rc),
	)
	return cmd
}
