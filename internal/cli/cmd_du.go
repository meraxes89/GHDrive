package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/meraxes89/GHDrive/internal/logx"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/spf13/cobra"
)

func newDuCmd(rc *rootContext) *cobra.Command {
	var (
		syncFirst bool
		depth     int
		topN      int
		sortBy    string
	)
	cmd := &cobra.Command{
		Use:   "du [remote-prefix]",
		Short: "Show offline disk usage, folder totals, top files, and dedup savings",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prefix := ""
			if len(args) == 1 {
				prefix = normalizeCLIRemoteRoot(args[0])
			}
			switch strings.ToLower(strings.TrimSpace(sortBy)) {
			case "size", "count", "name":
			default:
				return usageErr("invalid --sort %q (expected size, count, or name)", sortBy)
			}

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: syncFirst,
				NeedKey:    syncFirst,
				ReadOnlyDB: !syncFirst,
			}, func(app *App) error {
				if syncFirst {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
				}
				rep, err := app.Index.ComputeDU(cmd.Context(), manifest.DUOptions{
					Prefix: prefix,
					Depth:  depth,
					TopN:   topN,
					SortBy: sortBy,
				})
				if err != nil {
					if errors.Is(err, manifest.ErrNotFound) {
						return notFoundErr("path %q not found in local index", prefix)
					}
					return err
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, rep)
				}

				label := "/"
				if rep.Prefix != "" {
					label = rep.Prefix
				}
				fmt.Fprintf(rc.streams.Out, "Usage for %s\n", logx.SanitizeDisplay(label))
				fmt.Fprintf(rc.streams.Out, "  Logical:      %s (%d files, %d dirs)\n", formatBytes(rep.LogicalBytes), rep.FileCount, rep.DirCount)
				fmt.Fprintf(rc.streams.Out, "  Unique data:  %s\n", formatBytes(rep.UniqueSlicePlainBytes))
				fmt.Fprintf(rc.streams.Out, "  Dedup saved:  %s (%.2fx)\n", formatBytes(rep.DedupSavedBytes), rep.DedupRatio)
				fmt.Fprintf(rc.streams.Out, "  Physical enc: %s\n", formatBytes(rep.PhysicalBlobEncBytes))

				if len(rep.Folders) > 0 {
					fmt.Fprintln(rc.streams.Out, "\nFolders:")
					for _, f := range rep.Folders {
						fmt.Fprintf(rc.streams.Out, "  %10s  %6d files  %s\n",
							formatBytes(f.LogicalBytes), f.FileCount, logx.SanitizeDisplay(f.Path))
					}
				}
				if len(rep.TopFiles) > 0 {
					fmt.Fprintln(rc.streams.Out, "\nTop files:")
					for _, tf := range rep.TopFiles {
						fmt.Fprintf(rc.streams.Out, "  %10s  %s\n",
							formatBytes(tf.Bytes), logx.SanitizeDisplay(tf.Path))
					}
				}
				return nil
			})
		},
	}

	f := cmd.Flags()
	f.BoolVar(&syncFirst, "sync", false, "Sync remote manifest before computing usage")
	f.IntVar(&depth, "depth", 1, "Folder aggregation depth (0 = summary only, -1 = all)")
	f.IntVar(&topN, "top", 10, "Number of largest files to display (0 = omit)")
	f.StringVar(&sortBy, "sort", "size", "Sort folders by size, count, or name")
	return cmd
}
