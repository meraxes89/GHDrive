package cli

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/meraxes89/GHDrive/internal/update"
	"github.com/spf13/cobra"
)

func newSelfUpdateCmd(rc *rootContext) *cobra.Command {
	var (
		checkOnly      bool
		targetVersion  string
		allowDowngrade bool
		forceDev       bool
	)

	cmd := &cobra.Command{
		Use:   "selfupdate",
		Short: "Check for and install verified GHDrive updates from GitHub Releases",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !checkOnly && !rc.gf.yes && !rc.streams.IsTTYIn {
				return usageErr("selfupdate requires --yes in non-interactive mode (or use --check)")
			}

			opts := update.Options{
				CurrentVersion: buildVersion,
				TargetVersion:  targetVersion,
				GOOS:           runtime.GOOS,
				GOARCH:         runtime.GOARCH,
				AllowDowngrade: allowDowngrade,
				ForceDev:       forceDev,
				CheckOnly:      checkOnly,
			}

			if !checkOnly && !rc.gf.yes {
				// First check availability before prompting.
				chk := opts
				chk.CheckOnly = true
				pre, err := update.Run(cmd.Context(), chk)
				if err != nil {
					return mapUpdateError(err)
				}
				if !pre.UpdateAvail {
					if rc.gf.jsonOut {
						return writeJSON(rc.streams.Out, pre)
					}
					fmt.Fprintf(rc.streams.Out, "Already up to date (%s).\n", pre.CurrentVersion)
					return nil
				}
				if err := confirmAction(rc.streams, rc.gf.yes, fmt.Sprintf("Update GHDrive from %s to %s?", pre.CurrentVersion, pre.LatestVersion)); err != nil {
					return err
				}
			}

			res, err := update.Run(cmd.Context(), opts)
			if err != nil {
				return mapUpdateError(err)
			}
			if rc.gf.jsonOut {
				return writeJSON(rc.streams.Out, res)
			}
			switch {
			case res.Installed:
				fmt.Fprintf(rc.streams.Out, "Updated GHDrive from %s to %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.ExePath)
			case res.UpdateAvail:
				fmt.Fprintf(rc.streams.Out, "Update available: %s -> %s (asset: %s)\n", res.CurrentVersion, res.LatestVersion, res.AssetName)
			default:
				fmt.Fprintf(rc.streams.Out, "Already up to date (%s).\n", res.CurrentVersion)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.BoolVar(&checkOnly, "check", false, "Check for updates without downloading or installing")
	f.StringVar(&targetVersion, "version", "", "Install a specific release tag (e.g. v1.2.3)")
	f.BoolVar(&allowDowngrade, "allow-downgrade", false, "Allow installing an older release when --version is set")
	f.BoolVar(&forceDev, "force", false, "Allow updating a dev build")
	return cmd
}

func mapUpdateError(err error) error {
	switch {
	case errors.Is(err, update.ErrChecksumMismatch):
		return integrityErr("%v", err)
	case errors.Is(err, update.ErrDowngradeBlocked),
		errors.Is(err, update.ErrDevBuildBlocked),
		errors.Is(err, update.ErrUnsafeArchive),
		errors.Is(err, update.ErrSelfTestFailed),
		errors.Is(err, update.ErrRedirectBlocked):
		return conflictErr("%v", err)
	case errors.Is(err, update.ErrUnsupportedPlatform):
		return usageErr("%v", err)
	default:
		return err
	}
}
