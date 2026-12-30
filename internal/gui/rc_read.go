package gui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"

	"github.com/meraxes89/GHDrive/internal/bwlimit"
	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/progress"
)

func rcMountEmpty(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{"mountPoints": []any{}, "mountTypes": []any{}})
}

func rcMountDisabled(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCError(w, http.StatusNotImplemented, "FUSE mount is not supported in GHDrive")
}

func rcConfigDisabled(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCError(w, http.StatusNotImplemented, "vault configuration is managed via 'ghdrive setup'")
}

func rcNoopAuth(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func rcVersion(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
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
}

func rcListRemotes(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{"remotes": []string{VirtualRemoteName}})
}

func rcConfigDump(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{
		VirtualRemoteName: map[string]any{"type": "ghdrive", "readWrite": s.cfg.ReadWrite},
	})
}

func rcConfigGet(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
	if paramString(params, "name") != VirtualRemoteName {
		writeRCError(w, http.StatusNotFound, "unknown remote")
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"type": "ghdrive", "readWrite": s.cfg.ReadWrite})
}

func rcDisks(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	disks := []map[string]any{}
	if s.jail.Enabled() {
		disks = append(disks, map[string]any{"path": s.jail.Root(), "label": "local"})
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"disks": disks})
}

func rcOptionsGet(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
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
	writeRCJSON(w, http.StatusOK, map[string]any{"main": map[string]any{"BwLimit": bwStr}})
}

func rcOptionsInfo(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{"main": []any{}})
}

func rcOptionsSet(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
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
	up, down, err := bwlimit.ParseSpec(fmt.Sprintf("%v", rawVal), config.ParseSize)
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

func rcAbout(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	used, err := s.vault.About()
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"used": used})
}

func rcList(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, err := s.vault.List(tgt)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"list": items})
}

func rcStat(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	item, err := s.vault.Stat(tgt)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"item": item})
}

func rcServeList(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{"list": s.serves.List()})
}

func rcServeTypes(_ *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{"types": []string{"http"}})
}

func rcServeStart(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
	tgt, err := ParseRCPath(paramString(params, "fs"), "")
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "serve/start is restricted to ghdrive: remote")
		return
	}
	id, addr, err := s.serves.Start(tgt.Path, s.tlsCfg)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrTooManyServes) {
			code = http.StatusTooManyRequests
		}
		writeRCError(w, code, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"id": id, "addr": addr})
}

func rcServeStop(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
	if err := s.serves.Stop(paramString(params, "id")); err != nil {
		writeRCError(w, http.StatusNotFound, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func rcJobStatus(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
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
}

func rcJobStop(s *Server, w http.ResponseWriter, _ *http.Request, params map[string]any) {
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
}

func rcCoreStats(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, s.jobs.CoreStats())
}

func rcTransferred(s *Server, w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeRCJSON(w, http.StatusOK, map[string]any{"transferred": s.jobs.Transferred()})
}

func rcSync(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any) {
	if paramBool(params, "_async") {
		id, err := s.jobs.Start(s.jobContext(), func(ctx context.Context, _ int64, _ string, _ func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
			synced, err := s.vault.Sync(ctx)
			return map[string]any{"synced": synced}, err
		})
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	synced, err := s.vault.Sync(r.Context())
	if err != nil {
		writeRCError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"synced": synced})
}
