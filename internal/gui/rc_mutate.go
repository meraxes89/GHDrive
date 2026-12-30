package gui

import (
	"context"
	"errors"
	"net/http"

	"github.com/meraxes89/GHDrive/internal/progress"
)

func writeVaultErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrReadOnly), errors.Is(err, ErrForbiddenScope):
		writeRCError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrNotFound):
		writeRCError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrInvalidArg):
		writeRCError(w, http.StatusBadRequest, err.Error())
	default:
		writeRCError(w, http.StatusInternalServerError, err.Error())
	}
}

func requireReadWrite(s *Server, w http.ResponseWriter) bool {
	if !s.cfg.ReadWrite {
		writeRCError(w, http.StatusForbidden, ErrReadOnly.Error())
		return false
	}
	return true
}

func rcMkdir(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !requireReadWrite(s, w) {
		return
	}
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "local mkdir via HTTP is disabled")
		return
	}
	if err := s.vault.Mkdir(r.Context(), tgt.Path); err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func rcDeleteFile(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !requireReadWrite(s, w) {
		return
	}
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "local delete via HTTP is disabled")
		return
	}
	if err := s.vault.DeleteFile(r.Context(), tgt.Path); err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{})
}

func rcPurge(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !requireReadWrite(s, w) {
		return
	}
	tgt, err := ParseRCPath(paramString(params, "fs"), paramString(params, "remote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !tgt.IsVault {
		writeRCError(w, http.StatusForbidden, "local purge via HTTP is disabled")
		return
	}
	deleted, err := s.vault.Purge(r.Context(), tgt.Path)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

func rcMoveFile(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !requireReadWrite(s, w) {
		return
	}
	src, err := ParseRCPath(paramString(params, "srcFs"), paramString(params, "srcRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := ParseRCPath(paramString(params, "dstFs"), paramString(params, "dstRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !src.IsVault || !dst.IsVault {
		writeRCError(w, http.StatusForbidden, "movefile via HTTP is restricted to ghdrive: -> ghdrive:")
		return
	}
	if src.Path == "" || dst.Path == "" {
		writeRCError(w, http.StatusBadRequest, "srcRemote and dstRemote are required")
		return
	}
	if paramBool(params, "_async") {
		id, err := s.jobs.Start(s.jobContext(), func(ctx context.Context, _ int64, _ string, _ func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
			return map[string]any{"moved": true}, s.vault.MoveFile(ctx, src.Path, dst.Path)
		})
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	if err := s.vault.MoveFile(r.Context(), src.Path, dst.Path); err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"moved": true})
}

func rcCopyFile(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any) {
	if !requireReadWrite(s, w) {
		return
	}
	src, err := ParseRCPath(paramString(params, "srcFs"), paramString(params, "srcRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := ParseRCPath(paramString(params, "dstFs"), paramString(params, "dstRemote"))
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !src.IsVault || !dst.IsVault {
		writeRCError(w, http.StatusForbidden, "copyfile via HTTP is restricted to ghdrive: -> ghdrive: (use upload/download for local files)")
		return
	}
	if src.Path == "" || dst.Path == "" {
		writeRCError(w, http.StatusBadRequest, "srcRemote and dstRemote are required")
		return
	}
	if paramBool(params, "_async") {
		id, err := s.jobs.Start(s.jobContext(), func(ctx context.Context, _ int64, _ string, _ func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
			return map[string]any{"copied": true}, s.vault.CopyFile(ctx, src.Path, dst.Path)
		})
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	if err := s.vault.CopyFile(r.Context(), src.Path, dst.Path); err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, map[string]any{"copied": true})
}

func rcSyncTransfer(s *Server, w http.ResponseWriter, r *http.Request, params map[string]any, isMove bool) {
	if !requireReadWrite(s, w) {
		return
	}
	src, err := ParseRCPath(paramString(params, "srcFs"), "")
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	dst, err := ParseRCPath(paramString(params, "dstFs"), "")
	if err != nil {
		writeRCError(w, http.StatusBadRequest, err.Error())
		return
	}
	run := func(ctx context.Context, _ int64, _ string, report func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error) {
		return s.vault.SyncTransfer(ctx, src, dst, isMove, report)
	}
	if paramBool(params, "_async") {
		id, err := s.jobs.Start(s.jobContext(), run)
		if err != nil {
			writeRCError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		writeRCJSON(w, http.StatusOK, map[string]any{"jobid": id})
		return
	}
	out, err := run(r.Context(), 0, "", func(progress.Snapshot, []progress.ActiveItem) {})
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeRCJSON(w, http.StatusOK, out)
}
