package cli

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/volume"
	"github.com/spf13/cobra"
)

func newLsCmd(rc *rootContext) *cobra.Command {
	var longFmt, recursive, doSync bool
	cmd := &cobra.Command{
		Use:   "ls [remote-prefix]",
		Short: "List files and directories from local index (pass --sync to refresh)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prefix := ""
			if len(args) == 1 {
				prefix = normalizeCLIRemoteRoot(args[0])
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: doSync,
				NeedKey:    doSync,
				ReadOnlyDB: !doSync,
			}, func(app *App) error {
				if doSync {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				} else {
					rc.warnStaleIfNeeded(app.Index, false)
				}

				entries, err := app.Index.Entries().ListAll(false)
				if err != nil {
					return err
				}
				type row struct {
					Path    string `json:"path"`
					Kind    string `json:"kind"`
					Size    int64  `json:"size"`
					ModTime string `json:"mtime,omitempty"`
				}
				var rows []row
				seenDirs := make(map[string]bool)
				for _, e := range entries {
					if e.Kind == manifest.KindTombstone {
						continue
					}
					if prefix != "" && e.Path != prefix && !strings.HasPrefix(e.Path, prefix+"/") {
						continue
					}
					rel := e.Path
					if prefix != "" && strings.HasPrefix(e.Path, prefix+"/") {
						rel = strings.TrimPrefix(e.Path, prefix+"/")
					}
					if !recursive && strings.Contains(rel, "/") {
						dir := strings.SplitN(rel, "/", 2)[0]
						if !seenDirs[dir] {
							seenDirs[dir] = true
							rows = append(rows, row{Path: dir + "/", Kind: "dir"})
						}
						continue
					}
					kind := "file"
					if e.Kind == manifest.KindDir {
						kind = "dir"
						rel += "/"
					}
					mt := ""
					if e.ModTimeNS > 0 {
						mt = time.Unix(0, e.ModTimeNS).UTC().Format(time.RFC3339)
					}
					rows = append(rows, row{Path: rel, Kind: kind, Size: e.Size, ModTime: mt})
				}
				sort.Slice(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })

				for _, r := range rows {
					if rc.gf.jsonOut {
						if err := writeNDJSON(rc.streams.Out, r); err != nil {
							return err
						}
						continue
					}
					name := sanitizeDisplay(r.Path)
					if longFmt {
						fmt.Fprintf(rc.streams.Out, "%-4s %10s  %-20s  %s\n", r.Kind, formatBytes(r.Size), r.ModTime, name)
					} else {
						fmt.Fprintln(rc.streams.Out, name)
					}
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&longFmt, "long", "l", false, "Long listing with size and mtime")
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "List recursively")
	cmd.Flags().BoolVar(&doSync, "sync", false, "Refresh local index from remote before listing")
	return cmd
}

func newTreeCmd(rc *rootContext) *cobra.Command {
	var maxDepth int
	var doSync bool
	cmd := &cobra.Command{
		Use:   "tree [remote-prefix]",
		Short: "Display directory tree of live remote entries",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prefix := ""
			if len(args) == 1 {
				prefix = normalizeCLIRemoteRoot(args[0])
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: doSync,
				NeedKey:    doSync,
				ReadOnlyDB: !doSync,
			}, func(app *App) error {
				if doSync {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				} else {
					rc.warnStaleIfNeeded(app.Index, false)
				}
				entries, err := app.Index.Entries().ListAll(false)
				if err != nil {
					return err
				}
				var paths []string
				for _, e := range entries {
					if e.Kind != manifest.KindFile {
						continue
					}
					if prefix != "" && !strings.HasPrefix(e.Path, prefix+"/") && e.Path != prefix {
						continue
					}
					rel := e.Path
					if prefix != "" && strings.HasPrefix(e.Path, prefix+"/") {
						rel = strings.TrimPrefix(e.Path, prefix+"/")
					}
					if maxDepth > 0 && len(strings.Split(rel, "/")) > maxDepth {
						continue
					}
					paths = append(paths, rel)
				}
				sort.Strings(paths)
				for _, p := range paths {
					depth := strings.Count(p, "/")
					indent := strings.Repeat("  ", depth)
					fmt.Fprintf(rc.streams.Out, "%s├── %s\n", indent, sanitizeDisplay(path.Base(p)))
				}
				return nil
			})
		},
	}
	cmd.Flags().IntVar(&maxDepth, "depth", 0, "Maximum display depth (0 = unlimited)")
	cmd.Flags().BoolVar(&doSync, "sync", false, "Refresh local index before printing tree")
	return cmd
}

func newFindCmd(rc *rootContext) *cobra.Command {
	var prefix, typ string
	var caseSensitive, globMode, doSync bool
	cmd := &cobra.Command{
		Use:   "find <pattern>",
		Short: "Search live entries by name in Go (no SQLite wildcard traps)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pattern := args[0]
			normPrefix := normalizeCLIRemoteRoot(prefix)
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: doSync,
				NeedKey:    doSync,
				ReadOnlyDB: !doSync,
			}, func(app *App) error {
				if doSync {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				} else {
					rc.warnStaleIfNeeded(app.Index, false)
				}
				entries, err := app.Index.Entries().ListAll(false)
				if err != nil {
					return err
				}
				patCmp := pattern
				if !caseSensitive {
					patCmp = strings.ToLower(pattern)
				}
				for _, e := range entries {
					if e.Kind == manifest.KindTombstone {
						continue
					}
					if typ == "file" && e.Kind != manifest.KindFile {
						continue
					}
					if typ == "dir" && e.Kind != manifest.KindDir {
						continue
					}
					if normPrefix != "" && e.Path != normPrefix && !strings.HasPrefix(e.Path, normPrefix+"/") {
						continue
					}
					target := e.Path
					if !caseSensitive {
						target = strings.ToLower(target)
					}
					matched := false
					if globMode {
						ok, _ := path.Match(patCmp, path.Base(target))
						okFull, _ := path.Match(patCmp, target)
						matched = ok || okFull
					} else {
						matched = strings.Contains(target, patCmp)
					}
					if !matched {
						continue
					}
					if rc.gf.jsonOut {
						if err := writeNDJSON(rc.streams.Out, map[string]any{
							"path": e.Path,
							"size": e.Size,
						}); err != nil {
							return err
						}
					} else {
						fmt.Fprintln(rc.streams.Out, sanitizeDisplay(e.Path))
					}
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&prefix, "path", "", "Limit search to remote prefix")
	cmd.Flags().BoolVar(&caseSensitive, "case-sensitive", false, "Case-sensitive match")
	cmd.Flags().BoolVar(&globMode, "glob", false, "Match using glob syntax")
	cmd.Flags().StringVar(&typ, "type", "", "Filter by type: file or dir")
	cmd.Flags().BoolVar(&doSync, "sync", false, "Refresh local index before searching")
	return cmd
}

func newStatCmd(rc *rootContext) *cobra.Command {
	var doSync bool
	cmd := &cobra.Command{
		Use:   "stat <remote-path>",
		Short: "Inspect metadata, hash, and blob replicas for a remote path",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lp := normalizeCLIRemoteRoot(args[0])
			if err := manifest.ValidateLogicalPath(lp); err != nil {
				return err
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: doSync,
				NeedKey:    doSync,
				ReadOnlyDB: !doSync,
			}, func(app *App) error {
				if doSync {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				} else {
					rc.warnStaleIfNeeded(app.Index, false)
				}
				ent, ok, err := app.Index.Entries().Get(lp)
				if err != nil {
					return err
				}
				if !ok || ent.Kind == manifest.KindTombstone {
					return notFoundErr("path %q not found", lp)
				}
				type repInfo struct {
					ReleaseTag string `json:"release_tag"`
					GCState    uint8  `json:"gc_state"`
					EncSize    int64  `json:"enc_size"`
				}
				type refInfo struct {
					BlobID   string    `json:"blob_id"`
					Offset   int64     `json:"offset"`
					Length   int64     `json:"length"`
					Replicas []repInfo `json:"replicas"`
				}
				refs := make([]refInfo, 0, len(ent.Refs))
				for _, r := range ent.Refs {
					locs, _ := app.Index.Entries().GetBlobLocations(r.BlobID)
					reps := make([]repInfo, 0, len(locs))
					for _, l := range locs {
						reps = append(reps, repInfo{
							ReleaseTag: l.ReleaseTag,
							GCState:    uint8(l.GCState),
							EncSize:    l.EncSize,
						})
					}
					refs = append(refs, refInfo{
						BlobID:   fmt.Sprintf("%x", r.BlobID[:]),
						Offset:   r.Offset,
						Length:   r.Length,
						Replicas: reps,
					})
				}
				info := map[string]any{
					"path":         ent.Path,
					"kind":         ent.Kind,
					"size":         ent.Size,
					"mode":         fmt.Sprintf("%04o", ent.Mode),
					"mtime":        time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
					"content_hash": fmt.Sprintf("%x", ent.ContentHash[:]),
					"chunk_algo":   ent.ChunkAlgo,
					"hlc_wall_ms":  ent.HLC.WallMS,
					"hlc_logical":  ent.HLC.Logical,
					"device_id":    ent.DeviceID,
					"refs":         refs,
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, info)
				}
				fmt.Fprintf(rc.streams.Out, "Path:         %s\nSize:         %s (%d bytes)\nMode:         %s\nModTime:      %s\nContentHash:  %x\nChunkAlgo:    %s\nDeviceID:     %s\nRefs:         %d\n",
					sanitizeDisplay(ent.Path), formatBytes(ent.Size), ent.Size, fmt.Sprintf("%04o", ent.Mode),
					time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339), ent.ContentHash[:], ent.ChunkAlgo, ent.DeviceID, len(ent.Refs))
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&doSync, "sync", false, "Refresh local index before inspecting")
	return cmd
}

func newCatCmd(rc *rootContext) *cobra.Command {
	var noSync bool
	cmd := &cobra.Command{
		Use:   "cat <remote-path>",
		Short: "Stream decrypted, verified bytes of a remote file to stdout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rc.gf.jsonOut {
				return usageErr("cat outputs raw binary bytes and does not support --json")
			}
			lp := normalizeCLIRemoteRoot(args[0])
			if err := manifest.ValidateLogicalPath(lp); err != nil {
				return err
			}
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				if !noSync {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				}
				_, err := app.Engine.StreamFile(cmd.Context(), lp, rc.streams.Out)
				return err
			})
		},
	}
	cmd.Flags().BoolVar(&noSync, "no-sync", false, "Skip remote sync before streaming")
	return cmd
}

func newStatusCmd(rc *rootContext) *cobra.Command {
	var doSync bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show logical/physical usage, dedup ratio, outbox, and conflict summary",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: doSync,
				NeedKey:    doSync,
				ReadOnlyDB: !doSync,
			}, func(app *App) error {
				if doSync {
					if _, err := app.Manifest.SyncPull(cmd.Context()); err != nil {
						return err
					}
					_ = app.Index.SetState("last_synced_at", time.Now().UTC().Format(time.RFC3339))
				} else {
					rc.warnStaleIfNeeded(app.Index, false)
				}

				if doSync && app.Manifest != nil {
					rep, err := volume.ComputeStatus(cmd.Context(), app.Manifest)
					if err != nil {
						return err
					}
					if rc.gf.jsonOut {
						return writeJSON(rc.streams.Out, rep)
					}
					fmt.Fprintf(rc.streams.Out, "Live files:       %d\nLogical bytes:    %s\nUnique plain:     %s\nLive encrypted:   %s\nDup replicas:     %s\nRetiring enc:     %s\nOrphan enc:       %s\nData volumes:     %d\nMeta volumes:     %d\n",
						rep.LiveFiles, formatBytes(rep.LogicalBytes), formatBytes(rep.UniquePlainBytes),
						formatBytes(rep.LiveEncBytes), formatBytes(rep.DuplicateReplicaEncBytes),
						formatBytes(rep.RetiringEncBytes), formatBytes(rep.OrphanEncBytes),
						rep.DataVolumes, rep.MetaVolumes)
					return nil
				}

				// Local-only summary (no credentials needed).
				entries, err := app.Index.Entries().ListAll(false)
				if err != nil {
					return err
				}
				var liveFiles int
				var logical int64
				for _, e := range entries {
					if e.Kind == manifest.KindFile {
						liveFiles++
						logical += e.Size
					}
				}
				pendingOut, _ := app.Index.Outbox().HasPending()
				quarantined, _ := app.Index.Quarantine().List()
				conflicts, _ := app.Index.Entries().ValidateTreeConflicts()
				lastSync, _, _ := app.Index.GetState("last_synced_at")
				summary := map[string]any{
					"remote_checked":     false,
					"last_synced_at":     lastSync,
					"live_files":         liveFiles,
					"logical_bytes":      logical,
					"pending_outbox":     pendingOut,
					"quarantined_events": len(quarantined),
					"tree_conflicts":     len(conflicts),
				}
				if rc.gf.jsonOut {
					return writeJSON(rc.streams.Out, summary)
				}
				fmt.Fprintf(rc.streams.Out, "Remote checked:   false (local cache)\nLast synced:      %s\nLive files:       %d\nLogical bytes:    %s\nPending outbox:   %v\nQuarantined:      %d\nTree conflicts:   %d\n",
					lastSync, liveFiles, formatBytes(logical), pendingOut, len(quarantined), len(conflicts))
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&doSync, "sync", false, "Sync and query remote volume counts")
	return cmd
}
