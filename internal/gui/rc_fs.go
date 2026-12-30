package gui

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/bwlimit"
	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/progress"
)

func (s *Server) dispatchRC(w http.ResponseWriter, r *http.Request, call string, params map[string]any) {
	switch call {
	// Hard-disabled dangerous calls.
	// Return 501 (not 403) because rclone-web v1.2.3 treats ANY 403 from
	// background calls like core/command {command:"selfupdate",arg:["--check"]}
	// as an auth failure and immediately logs the user out.
	case "core/command":
		writeRCError(w, http.StatusNotImplemented, "core/command is disabled for security")
		return

	// Unsupported rclone subsystems (clean 501 responses).
	case "mount/listmounts", "mount/types":
		writeRCJSON(w, http.StatusOK, map[string]any{"mountPoints": []any{}, "mountTypes": []any{}})
		return
	case "mount/mount", "mount/unmount":
		writeRCError(w, http.StatusNotImplemented, "FUSE mount is not supported in GHDrive")
		return
	case "config/create", "config/update", "config/delete", "config/paths", "config/setpath", "config/providers":
		writeRCError(w, http.StatusNotImplemented, "vault configuration is managed via 'ghdrive setup'")
		return

	// Auth & discovery.
	case "noopauth":
		writeRCJSON(w, http.StatusOK, map[string]any{})
		return
	case "core/version":
		ver := s.deps.BuildInfo.Version
		if ver == "" {
			ver = "dev"
		}
		writeRCJSON(w, http.StatusOK, map[string]any{
			"version":    "ghdrive-" + ver,
			"goVersion":  runtime.Version(),
			"os":         runtime.GOOS,
			"arch":       runtime.GOARCH,
			"decomposed": []int{0, 1, 0},
		})
		return
	case "config/listremotes":
		writeRCJSON(w, http.StatusOK, map[string]any{
			"remotes": []string{VirtualRemoteName},
		})
		return
	case "config/dump":
		// Zero-secret boundary: never expose token, key, or passphrase.
		writeRCJSON(w, http.StatusOK, map[string]any{
			VirtualRemoteName: map[string]any{
				"type":      "ghdrive",
				"readWrite": s.cfg.ReadWrite,
			},
		})
		return
	case "config/get":
		name := paramString(params, "name")
		if name != VirtualRemoteName {
			writeRCError(w, http.StatusNotFound, "unknown remote")
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{
			"type":      "ghdrive",
			"readWrite": s.cfg.ReadWrite,
		})
		return
	case "core/disks":
		disks := []map[string]any{}
		if s.jail.Enabled() {
			disks = append(disks, map[string]any{
				"path":  s.jail.Root(),
				"label": "local",
			})
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"disks": disks})
		return

	// Options (only validated bwlimit is mutable).
	case "options/get":
		bwStr := "off"
		if s.deps.BW != nil {
			tx, txOff := s.deps.BW.Tx.Status()
			rx, rxOff := s.deps.BW.Rx.Status()
			if !txOff || !rxOff {
				if tx == rx {
					bwStr = fmt.Sprintf("%dB", tx)
				} else {
					bwStr = fmt.Sprintf("%dB:%dB", tx, rx)
				}
			}
		}
		writeRCJSON(w, http.StatusOK, map[string]any{
			"main": map[string]any{
				"BwLimit": bwStr,
			},
		})
		return
	case "options/info":
		writeRCJSON(w, http.StatusOK, map[string]any{"main": []any{}})
		return
	case "options/set":
		s.rcOptionsSet(w, params)
		return

	// Vault usage & browsing.
	case "operations/about":
		s.rcAbout(w)
		return
	case "operations/list":
		s.rcList(w, params)
		return
	case "operations/stat":
		s.rcStat(w, params)
		return

	// Hardened ephemeral download bridge.
	case "serve/list":
		writeRCJSON(w, http.StatusOK, map[string]any{"list": s.serves.List()})
		return
	case "serve/types":
		writeRCJSON(w, http.StatusOK, map[string]any{"types": []string{"http"}})
		return
	case "serve/start":
		s.rcServeStart(w, params)
		return
	case "serve/stop":
		id := paramString(params, "id")
		if err := s.serves.Stop(id); err != nil {
			writeRCError(w, http.StatusNotFound, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{})
		return

	// Jobs & live stats.
	case "job/status":
		id, ok := paramInt64(params, "jobid")
		if !ok {
			writeRCError(w, http.StatusBadRequest, "missing or invalid jobid")
			return
		}
		st, err := s.jobs.Status(id)
		if err != nil {
			writeRCError(w, http.StatusNotFound, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, st)
		return
	case "job/stop":
		id, ok := paramInt64(params, "jobid")
		if !ok {
			writeRCError(w, http.StatusBadRequest, "missing or invalid jobid")
			return
		}
		if err := s.jobs.Stop(id); err != nil {
			writeRCError(w, http.StatusNotFound, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{})
		return
	case "core/stats":
		writeRCJSON(w, http.StatusOK, s.jobs.CoreStats())
		return
	case "core/transferred":
		writeRCJSON(w, http.StatusOK, map[string]any{"transferred": s.jobs.Transferred()})
		return

	// On-demand vault sync.
	case "ghdrive/sync":
		s.rcSync(w, r, params)
		return

	// Mutating operations (Commit 5 implements coalesce.go / mutate.go).
	case "operations/mkdir":
		s.rcMkdir(w, r, params)
		return
	case "operations/deletefile":
		s.rcDeleteFile(w, r, params)
		return
	case "operations/purge":
		s.rcPurge(w, r, params)
		return
	case "operations/movefile":
		s.rcMoveFile(w, r, params)
		return
	case "operations/copyfile":
		s.rcCopyFile(w, r, params)
		return
	case "sync/copy":
		s.rcSyncTransfer(w, r, params, false)
		return
	case "sync/move":
		s.rcSyncTransfer(w, r, params, true)
		return
	default:
		writeRCError(w, http.StatusNotFound, fmt.Sprintf("unknown RC endpoint: %s", call))
	}
}

func (s *Server) rcOptionsSet(w http.ResponseWriter, params map[string]any) {
	mainMap, ok := params["main"].(map[string]any)
	if !ok {
		writeRCError(w, http.StatusNotImplemented, "only main.BwLimit is mutable in GHDrive")
		return
	}
	for k := range mainMap {
		if !strings.EqualFold(k, "BwLimit") {
			writeRCError(w, http.StatusNotImplemented, fmt.Sprintf("option %q is not mutable in GHDrive", k))
			return
		}
	}
	rawVal, ok := mainMap["BwLimit"]
	if !ok {
		writeRCJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if s.deps.BW == nil {
		writeRCError(w, http.StatusNotImplemented, "bandwidth limiter not configured")
		return
	}
	spec := fmt.Sprintf("%v", rawVal)
	up, down, err := bwlimit.ParseSpec(spec, config.ParseSize)
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.deps.BW.Tx.SetRate(up); err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.deps.BW.Rx.SetRate(down); err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) rcAbout(w http.ResponseWriter) {
	s.mu.Lock()
	if !s.aboutAt.IsZero() && time.Since(s.aboutAt) < 5*time.Second {
		used := s.aboutUsed
		s.mu.Unlock()
		writeRCJSON(w, http.StatusOK, map[string]any{"used": used})
		return
	}
	s.mu.Unlock()

	entries, err := s.deps.Index.Entries().ListAll(false)
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var used int64
	for _, ent := range entries {
		if ent.Kind == manifest.KindFile {
			used += ent.Size
		}
	}
	s.mu.Lock()
	s.aboutUsed = used
	s.aboutAt = time.Now()
	s.mu.Unlock()
	writeRCJSON(w, http.StatusOK, map[string]any{"used": used})
}

type rcListItem struct {
	Path     string `json:"Path"`
	Name     string `json:"Name"`
	Size     int64  `json:"Size"`
	MimeType string `json:"MimeType,omitempty"`
	ModTime  string `json:"ModTime"`
	IsDir    bool   `json:"IsDir"`
}

func (s *Server) rcList(w http.ResponseWriter, params map[string]any) {
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		s.rcListLocal(w, tgt.Path)
		return
	}

	items, err := s.listVaultChildren(tgt.Path)
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"list": items})
}

func (s *Server) rcStat(w http.ResponseWriter, params map[string]any) {
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		abs, err := s.jail.Resolve(tgt.Path)
		if err != nil {
			writeRCError(w, http.StatusForbidden, err.Error())
			return
		}
		info, err := os.Lstat(abs)
		if err != nil {
			writeRCError(w, http.StatusNotFound, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{
			"item": rcListItem{
				Path:    filepath.ToSlash(tgt.Path),
				Name:    info.Name(),
				Size:    info.Size(),
				ModTime: info.ModTime().UTC().Format(time.RFC3339Nano),
				IsDir:   info.IsDir(),
			},
		})
		return
	}
	if tgt.Path == "" {
		writeRCJSON(w, http.StatusOK, map[string]any{
			"item": rcListItem{Path: "", Name: "", Size: 0, ModTime: time.Unix(0, 0).UTC().Format(time.RFC3339), IsDir: true},
		})
		return
	}
	ent, ok, err := s.deps.Index.Entries().Get(tgt.Path)
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok || ent.Kind == manifest.KindTombstone {
		writeRCError(w, http.StatusNotFound, "not found")
		return
	}
	mt := ""
	if ent.Kind == manifest.KindFile {
		mt = mime.TypeByExtension(strings.ToLower(path.Ext(ent.Path)))
	}
	writeRCJSON(w, http.StatusOK, map[string]any{
		"item": rcListItem{
			Path:     ent.Path,
			Name:     path.Base(ent.Path),
			Size:     ent.Size,
			MimeType: mt,
			ModTime:  time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
			IsDir:    ent.Kind == manifest.KindDir,
		},
	})
}

func (s *Server) listVaultChildren(logicalDir string) ([]rcListItem, error) {
	var entries []manifest.FileEntry
	var err error
	if logicalDir == "" {
		entries, err = s.deps.Index.Entries().ListAll(false)
	} else {
		entries, err = s.deps.Index.Entries().ListLiveChildren(logicalDir)
	}
	if err != nil {
		return nil, err
	}
	prefixSlash := ""
	if logicalDir != "" {
		prefixSlash = logicalDir + "/"
	}
	seen := make(map[string]rcListItem)
	for _, ent := range entries {
		if ent.Kind == manifest.KindTombstone {
			continue
		}
		if prefixSlash != "" && !strings.HasPrefix(ent.Path, prefixSlash) {
			continue
		}
		rem := strings.TrimPrefix(ent.Path, prefixSlash)
		if rem == "" {
			continue
		}
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			dirName := rem[:slash]
			if existing, ok := seen[dirName]; !ok || !existing.IsDir {
				full := dirName
				if logicalDir != "" {
					full = logicalDir + "/" + dirName
				}
				seen[dirName] = rcListItem{
					Path:    full,
					Name:    dirName,
					Size:    0,
					ModTime: time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
					IsDir:   true,
				}
			}
			continue
		}
		full := rem
		if logicalDir != "" {
			full = logicalDir + "/" + rem
		}
		if ent.Kind == manifest.KindDir {
			seen[rem] = rcListItem{
				Path:    full,
				Name:    rem,
				Size:    0,
				ModTime: time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
				IsDir:   true,
			}
		} else {
			seen[rem] = rcListItem{
				Path:     full,
				Name:     rem,
				Size:     ent.Size,
				MimeType: mime.TypeByExtension(strings.ToLower(path.Ext(rem))),
				ModTime:  time.Unix(0, ent.ModTimeNS).UTC().Format(time.RFC3339Nano),
				IsDir:    false,
			}
		}
	}
	out := make([]rcListItem, 0, len(seen))
	for _, it := range seen {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *Server) rcListLocal(w http.ResponseWriter, rawPath string) {
	abs, err := s.jail.Resolve(rawPath)
	if err != nil {
		writeRCError(w, http.StatusForbidden, err.Error())
		return
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		writeRCError(w, http.StatusNotFound, err.Error())
		return
	}
	out := make([]rcListItem, 0, len(des))
	for _, de := range des {
		info, err := de.Info()
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		out = append(out, rcListItem{
			Path:    filepath.ToSlash(filepath.Join(rawPath, de.Name())),
			Name:    de.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC().Format(time.RFC3339Nano),
			IsDir:   de.IsDir(),
		})
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"list": out})
}

func (s *Server) rcServeStart(w http.ResponseWriter, params map[string]any) {
	tgt, err := ParseRCPath(paramString(params, "fs"), "")
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "serve/start is restricted to ghdrive: remote")
		return
	}
	// Intentionally ignore client-supplied addr and allow_origin!
	id, addr, err := s.serves.Start(tgt.Path, s.tlsCfg)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrTooManyServes) {
			code = http.StatusTooManyRequests
		}
		writeRCError(w, code, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{
		"id":   id,
		"addr": addr,
	})
}

func (s *Server) rcSync(w http.ResponseWriter, r *http.Request, params map[string]any) {
	if s.deps.SyncGuarded == nil {
		writeRCJSON(w, http.StatusOK, map[string]any{"synced": false})
		return
	}
	run := func(ctx context.Context) error {
		s.mutateMu.Lock()
		defer s.mutateMu.Unlock()
		err := s.deps.SyncGuarded(ctx)
		s.invalidateAboutCache()
		return err
	}
	if paramBool(params, "_async") {
		id, err := s.jobs.Start(r.Context(), func(ctx context.Context, _ int64, _ string, _ func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
			return map[string]any{"synced": true}, run(ctx)
		})
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	if err := run(r.Context()); err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"synced": true})
}
