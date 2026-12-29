package cli

import (
	"context"
	"errors"
	"fmt"
	"syscall"

	"github.com/spf13/cobra"
)

// globalFlags holds root-level CLI options shared by all subcommands.
type globalFlags struct {
	envFile    string
	repo       string
	apiURL     string
	uploadURL  string
	stateDir   string
	cacheDir   string
	localStore string
	keyStdin   bool
	jsonOut    bool
	quiet      bool
	verbose    bool
	noProgress bool
	dryRun     bool
	yes        bool
}

type rootContext struct {
	streams     IOStreams
	gf          *globalFlags
	primaryCtx  context.Context
	shutdownCtx context.Context
}

// Execute runs the GHDrive CLI and returns a deterministic exit code.
func Execute(args []string, streams IOStreams) int {
	gf := &globalFlags{}
	primaryCtx, shutdownCtx, cleanup := signalContexts(streams, false)
	defer cleanup()

	rc := &rootContext{
		streams:     streams,
		gf:          gf,
		primaryCtx:  primaryCtx,
		shutdownCtx: shutdownCtx,
	}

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
	pf.BoolVarP(&gf.quiet, "quiet", "q", false, "Suppress progress and non-error info on stderr")
	pf.BoolVarP(&gf.verbose, "verbose", "v", false, "Verbose diagnostic output on stderr")
	pf.BoolVar(&gf.noProgress, "no-progress", false, "Disable progress output")
	pf.BoolVarP(&gf.dryRun, "dry-run", "n", false, "Preview side effects without mutating state")
	pf.BoolVarP(&gf.yes, "yes", "y", false, "Skip interactive confirmation prompts (does not imply --execute)")

	cmd.AddCommand(
		newVersionCmd(rc),
		newInitCmd(rc),
		newDoctorCmd(rc),
		newSyncCmd(rc),
		newCompactCmd(rc),
		newRebuildIndexCmd(rc),
		newPushCmd(rc),
		newPullCmd(rc),
		newLsCmd(rc),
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
